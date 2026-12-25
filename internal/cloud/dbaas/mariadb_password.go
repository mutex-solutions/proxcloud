package dbaas

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// resetTimes bounds a reset, counted from its start: the operator must have tried a login after try, the server must have
// taken the new password after take, the old one must work again after back, and the answer is there after all, short of
// the minute after which a reverse proxy gives up. After claim another request, or the sweep, may finish what one left. A
// variable for the tests only.
var resetTimes = struct{ try, take, back, all, claim, poll time.Duration }{
	10 * time.Second, 35 * time.Second, 50 * time.Second, 55 * time.Second, 2 * time.Minute, time.Second}

const (
	// annotationPasswordReset is on the Secret of an account while its reset is not over: until when the request that
	// runs it has it, a space, and the name of its login, which nobody else has. A login's own Secret has loginMark.
	annotationPasswordReset = "proxcloud.io/password-reset"
	loginMark               = "login"
	// previousPassword is the key of the old password next to the new one, for as long. One write sets the two, so
	// whoever reads the new one sees that it may not work.
	previousPassword = "previous-password"
)

// errResetRuns: two resets of one account at a time would put back each other's password.
var errResetRuns = conflict("Another request is resetting this password, so nothing was changed. Try again in a few minutes")

// resetMariaDBPassword gives user a new password and returns it once the server takes it. When it does not, the old one is
// put back, and the answer says whether that one was seen to work.
//
// Read in mariadb-operator 26.10.2: it changes the account from the Secret, at once when the Secret has its label
// (user_indexes.go), but only while every instance is ready (pkg/controller/sql, waitForMariaDB). It says nowhere that it
// did, so a login is the proof. The portal cannot make one, because the load balancer lets the customer's addresses in
// alone. The operator can (mariaDBLogin). The login is made first, and the operator must have tried it: a webhook or an
// operator that is away, or a missing right, is found before anything changed.
func (s *Service) resetMariaDBPassword(ctx context.Context, projectID, dbID, user, secretName string) (string, error) {
	start, ns := time.Now(), NamespaceFor(projectID)
	all, cancel := context.WithDeadline(context.WithoutCancel(ctx), start.Add(resetTimes.all)) // also when the caller is gone
	defer cancel()
	ctx, cancel = context.WithDeadline(ctx, start.Add(resetTimes.take))
	defer cancel()

	secret, err := s.api.GetCore(ctx, "secrets", ns, secretName)
	if err != nil {
		return "", fmt.Errorf("dbaas: rotate password: %w", err)
	}
	if op, until := resetOf(secret); op != "" && time.Now().Before(until) {
		return "", errResetRuns
	}
	before := digStr(secret, "data", previousPassword) // of a reset that did not end; base64, it goes back as it is
	if before == "" {
		before = digStr(secret, "data", "password")
	}
	if before == "" {
		return "", conflict("The credentials of this database are not ready yet")
	}
	dbs, err := s.api.ListCRs(ctx, "k8s.mariadb.com", "v1alpha1", "mariadbs", ns, "")
	if err != nil {
		return "", fmt.Errorf("dbaas: rotate password: %w", err)
	}
	i := slices.IndexFunc(dbs, func(db map[string]any) bool { return digStr(db, "metadata", "name") == dbID })
	if i < 0 {
		return "", conflict("This database is not ready yet")
	}
	if digStr(readyCondition(dbs[i]), "status") != "True" {
		msg := "A MariaDB database takes a new password only while all its instances are ready, so nothing was changed. Try again when they are"
		if says := readyMessage(dbs[i]); says != "" {
			msg += ". The database operator says: " + says
		}
		return "", conflict(msg)
	}
	password, err := generatePassword()
	if err != nil {
		return "", err
	}
	suffix, err := generatePassword() // only its randomness: nothing of the password goes into a name
	if err != nil {
		return "", err
	}

	login := dbID + "-login-" + strings.ToLower(suffix[:10])
	defer s.deleteLogin(all, ns, login)
	err = s.mariaDBLogin(ctx, projectID, dbID, user, password, login, "1s")
	if err == nil {
		try, cancel := context.WithDeadline(ctx, start.Add(resetTimes.try))
		err = s.awaitLogin(try, ns, login, false)
		cancel()
	}
	if kamajik8s.Forbidden(err) {
		return "", httpx.NewError(http.StatusConflict, http.StatusConflict,
			"The portal may not check a new password on this database cluster, so nothing was changed. Ask your platform operator to update the platform, or to apply deploy/dbaas-cluster/rbac.yaml again").WithCause(err)
	}
	if err != nil {
		return "", resetFailed("The database operator does not answer, so nothing was changed. Try again in a few minutes", err)
	}

	// Only over the Secret read above: a reset that wrote meanwhile keeps its password, and this one changed nothing.
	err = s.api.MergePatchCore(ctx, "secrets", ns, secretName, map[string]any{
		"metadata": map[string]any{"resourceVersion": digStr(secret, "metadata", "resourceVersion"), "labels": map[string]any{labelMariaDBWatch: ""},
			"annotations": map[string]any{annotationPasswordReset: time.Now().Add(resetTimes.claim).UTC().Format(time.RFC3339Nano) + " " + login}},
		"data": map[string]any{"password": base64.StdEncoding.EncodeToString([]byte(password)), previousPassword: before}})
	var refused *kamajik8s.APIError
	if errors.As(err, &refused) && refused.Status < http.StatusInternalServerError {
		if refused.Status == http.StatusConflict {
			return "", errResetRuns
		}
		return "", resetFailed("The database cluster refused the new password, so nothing was changed", err)
	}
	if err == nil {
		if err = s.awaitLogin(ctx, ns, login, true); err == nil {
			if err = s.changeReset(all, ns, secretName, login, true); err == nil {
				return password, nil
			}
		}
	}
	// Also when the write failed: it may have arrived.
	back, cancel := context.WithDeadline(all, start.Add(resetTimes.back))
	defer cancel()
	if berr := s.putPasswordBack(back, projectID, dbID, user, secretName, login); berr != nil {
		return "", resetFailed("The database did not confirm the new password in time, so it is not handed out. The old one is being put back, but it could not be checked yet. "+
			"Try the old one in a few minutes. If it is refused, reset the password again", errors.Join(err, berr))
	}
	return "", resetFailed("The database did not take the new password in time, so the old one stays: it was checked and works. Try again in a few minutes", err)
}

func resetFailed(msg string, cause error) error {
	return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, msg).WithCause(cause)
}

// resetOf is the reset an account's Secret is in ("" when in none), and until when its request has it.
func resetOf(secret map[string]any) (op string, until time.Time) {
	at, op, _ := strings.Cut(digStr(secret, "metadata", "annotations", annotationPasswordReset), " ")
	until, _ = time.Parse(time.RFC3339, at) // one that cannot be read is over
	return op, until
}

// mariaDBLogin has the operator sign in to the database with password until it works, every retry. A Connection with a
// health check is Ready once a login at the primary worked (connection_controller.go). It has a Secret of its own, whose
// name nobody used before, so it never tries an older password the operator still remembers. With that Secret the cluster
// deletes the Connection, and what the operator made for it.
func (s *Service) mariaDBLogin(ctx context.Context, projectID, dbID, user, password, name, retry string) error {
	ns := NamespaceFor(projectID)
	labels := map[string]string{LabelProject: projectID, LabelService: s.serviceID, LabelManagedBy: ManagedByValue}
	if err := s.api.ApplySecret(ctx, ns, name, map[string]string{"password": password}, labels, map[string]string{annotationPasswordReset: loginMark}); err != nil {
		return err
	}
	owner, err := s.api.GetCore(ctx, "secrets", ns, name)
	if err != nil {
		return err
	}
	return s.api.ApplyCR(ctx, "k8s.mariadb.com", "v1alpha1", "connections", map[string]any{
		"apiVersion": "k8s.mariadb.com/v1alpha1", "kind": "Connection",
		"metadata": map[string]any{"name": name, "namespace": ns, "ownerReferences": []any{
			map[string]any{"apiVersion": "v1", "kind": "Secret", "name": name, "uid": digStr(owner, "metadata", "uid")}}},
		"spec": map[string]any{
			"mariaDbRef": map[string]any{"name": dbID}, "username": user,
			"passwordSecretKeyRef": map[string]any{"name": name, "key": "password"},
			"secretName":           name + "-dsn", // the operator's own output, by default under the Connection's name
			// Without a health check the operator calls a Connection Ready that it never tried.
			"healthCheck": map[string]any{"interval": "1h", "retryInterval": retry},
		},
	})
}

// deleteLogin: one that stays behind is deleted by the sweep (settleResets).
func (s *Service) deleteLogin(ctx context.Context, ns, name string) {
	if err := s.api.DeleteSecret(ctx, ns, name); err != nil {
		slog.WarnContext(ctx, "dbaas: the login check of a password reset stays behind until the next sweep", "namespace", ns, "secret", name, "error", err)
	}
}

// passwordTaken is the refusal of a user that has as many connections as it may have (1226): the server looks at the
// password first (1045). Nothing may stand before it in quotes, because a user can be named after anything in it.
var passwordTaken = regexp.MustCompile(`^[^']*Error 1226 \(42000\): User '[^']*' has exceeded the 'max_user_connections' resource`)

// awaitLogin waits until the operator has tried a login of mariaDBLogin or, with works, until the login worked.
func (s *Service) awaitLogin(ctx context.Context, ns, name string, works bool) error {
	last := errors.New("the operator has not tried it")
	for {
		list, err := s.api.ListCRs(ctx, "k8s.mariadb.com", "v1alpha1", "connections", ns, "")
		if err != nil && ctx.Err() == nil {
			last = err
		}
		for _, c := range list {
			if digStr(c, "metadata", "name") != name {
				continue
			}
			status, msg := digStr(readyCondition(c), "status"), digStr(readyCondition(c), "message")
			if status == "True" || passwordTaken.MatchString(msg) || (!works && status != "") {
				return nil
			}
			if msg != "" {
				last = errors.New(msg)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("no login: %w", last)
		case <-time.After(resetTimes.poll):
		}
	}
}

// changeReset changes the Secret of an account whose reset is still op's: it puts the old password back or, with end, ends
// the reset with the password the Secret has.
func (s *Service) changeReset(ctx context.Context, ns, name, op string, end bool) error {
	for try := 1; ; try++ {
		secret, err := s.api.GetCore(ctx, "secrets", ns, name)
		if err == nil {
			has, _ := resetOf(secret)
			if end && try > 1 && secret != nil && has == "" {
				return nil // the write of an earlier try arrived, its answer did not
			}
			if has != op {
				return errors.New("the reset is not in the Secret, or another one is")
			}
			patch := map[string]any{"metadata": map[string]any{"resourceVersion": digStr(secret, "metadata", "resourceVersion")},
				"data": map[string]any{"password": digStr(secret, "data", previousPassword)}}
			if end {
				patch["metadata"].(map[string]any)["annotations"] = map[string]any{annotationPasswordReset: nil}
				patch["data"] = map[string]any{previousPassword: nil}
			}
			if err = s.api.MergePatchCore(ctx, "secrets", ns, name, patch); err == nil {
				return nil
			}
		}
		if try == 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(resetTimes.poll):
		}
	}
}

// putPasswordBack writes the old password again and ends the reset op once a login with it worked: the server may have
// taken the new one, and then has the old one again only when the operator got to it. Until then the reset stays open, so
// nobody is shown a password, and the next reset or the sweep goes on with it.
func (s *Service) putPasswordBack(ctx context.Context, projectID, dbID, user, secretName, op string) error {
	ns, login := NamespaceFor(projectID), op+"-old"
	if err := s.changeReset(ctx, ns, secretName, op, false); err != nil {
		return err
	}
	data, err := s.api.GetSecretData(ctx, ns, secretName)
	if err != nil {
		return err
	}
	// Not every second: it can stay for as long as an instance is away, and the customer reads the refusals in the log.
	if err := s.mariaDBLogin(ctx, projectID, dbID, user, string(data[previousPassword]), login, "5s"); err != nil {
		return err
	}
	if err := s.awaitLogin(ctx, ns, login, true); err != nil {
		return err
	}
	if err := s.changeReset(ctx, ns, secretName, op, true); err != nil {
		return err
	}
	s.deleteLogin(ctx, ns, login)
	return nil
}

// settleResets finishes the resets whose request ended without knowing which password works, or with the API process, and
// deletes the logins nobody waits for. secrets are the provider's in one namespace.
//
// ponytail: one after the other, each for as long as the operator gets to try a login. Side by side when many databases at
// a time have an open reset.
func (s *Service) settleResets(ctx context.Context, ns, projectID string, secrets []map[string]any) error {
	var errs []error
	waits := map[string]bool{}
	for _, sec := range secrets {
		op, until := resetOf(sec)
		if op == "" {
			continue
		}
		waits[op+"-old"] = true
		if time.Now().Before(until) {
			continue
		}
		name := digStr(sec, "metadata", "name")
		dbID, _, _ := strings.Cut(op, "-login-")
		app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
		if err == nil && (app == nil || dig(app, "metadata", "deletionTimestamp") != nil) {
			continue // its Secrets go with the database
		}
		if err == nil {
			var data map[string][]byte
			if data, err = s.api.GetSecretData(ctx, ns, name); err == nil {
				user := string(data["username"]) // the Secret of the engine's own account names none
				if user == "" {
					user = DefaultUser(EngineMariaDB, dbID)
				}
				one, cancel := context.WithTimeout(ctx, resetTimes.try)
				err = s.putPasswordBack(one, projectID, dbID, user, name, op)
				cancel()
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("database %s: the old password in %s is not checked yet: %w", dbID, name, err))
		}
	}
	for _, sec := range secrets {
		name := digStr(sec, "metadata", "name")
		made, err := time.Parse(time.RFC3339, digStr(sec, "metadata", "creationTimestamp"))
		if digStr(sec, "metadata", "annotations", annotationPasswordReset) == loginMark && !waits[name] && err == nil && time.Since(made) > resetTimes.claim {
			s.deleteLogin(ctx, ns, name)
		}
	}
	return errors.Join(errs...)
}
