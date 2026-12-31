package project

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestCatalogImportJournalAndAcknowledgement(t *testing.T) {
	db := kamajiGroupsLeaseDB(t) // isolated schema on a disposable Unix socket
	ctx := t.Context()
	repo := media.NewRepo(db)
	if err := repo.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.C("auditEvent").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	const releaseID = "opnsense-26.7-dvd-amd64"
	const rawSum = "1efd5dc9fa12a1f93571183fe5e3823e22e332872de8417fafb5e4e4d48d5dcd"
	const payload = "synthetic staged ISO"
	const task = "UPID:pve1:0020BF34:01544F11:6AF17B5C:imgcopy::portal@pve!test:"
	const store = "catalog-iso"
	ca := strings.Repeat("a", 64)
	for _, mode := range []string{"ready", "busy provider", "lost response", "stopped absent", "interrupted stage"} {
		t.Run(mode, func(t *testing.T) {
			loseReply := mode == "lost response"
			var stoppedAbsent, changedBacking, changedFile atomic.Bool
			var currentRef, pendingRef, loseRemovalReadback atomic.Bool
			stoppedAbsent.Store(mode == "stopped absent")
			serviceID := pgdoc.NewID()
			var posts, deletes, stagedCount, arrivals atomic.Int32
			ctime := time.Now().Unix() + 1
			admit := make(chan struct{})
			var filename atomic.Value
			filename.Store("")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const prefix = "/api2/json"
				switch strings.TrimPrefix(r.URL.Path, prefix) {
				case "/storage":
					path := "/mnt/iso"
					if changedBacking.Load() {
						path = "/mnt/other"
					}
					fmt.Fprintf(w, `{"data":[{"storage":%q,"content":"iso","type":"dir","nodes":"pve1","path":%q}]}`, store, path)
				case "/cluster/status":
					fmt.Fprint(w, `{"data":[{"type":"node","name":"pve1","local":1}]}`)
				case "/nodes/pve1/status":
					fmt.Fprint(w, `{"data":{"rootfs":{"total":107374182400,"avail":75161927680}}}`)
				case "/nodes/pve1/storage":
					fmt.Fprintf(w, `{"data":[{"storage":%q,"type":"dir","content":"iso","active":1,"enabled":1,"total":107374182400,"avail":75161927680}]}`, store)
				case "/nodes/pve1/certificates/info":
					fmt.Fprintf(w, `{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, ca)
				case "/nodes/pve1/storage/" + store + "/content":
					if name := filename.Load().(string); name != "" {
						stamp := ctime
						if changedFile.Load() {
							stamp++
						}
						fmt.Fprintf(w, `{"data":[{"volid":%q,"content":"iso","size":%d,"ctime":%d}]}`, store+":iso/"+name, len(payload), stamp)
					} else if loseRemovalReadback.Swap(false) {
						fmt.Fprint(w, `{"data":null}`)
					} else {
						fmt.Fprint(w, `{"data":[]}`)
					}
				case "/nodes/pve1/storage/" + store + "/content/iso/" + filename.Load().(string):
					if r.Method != http.MethodDelete {
						t.Errorf("unexpected storage method %s", r.Method)
					}
					deletes.Add(1)
					filename.Store("")
					fmt.Fprintf(w, `{"data":%q}`, task)
				case "/cluster/resources":
					fmt.Fprint(w, `{"data":[{"type":"qemu","node":"pve1","vmid":201}]}`)
				case "/nodes/pve1/qemu/201/config":
					if currentRef.Load() {
						fmt.Fprintf(w, `{"data":{"ide0":%q}}`, store+":iso/"+filename.Load().(string)+",media=cdrom")
					} else {
						fmt.Fprint(w, `{"data":{"name":"server"}}`)
					}
				case "/nodes/pve1/qemu/201/pending":
					if pendingRef.Load() {
						fmt.Fprintf(w, `{"data":[{"key":"ide0","pending":%q}]}`, store+":iso/"+filename.Load().(string)+",media=cdrom")
					} else {
						fmt.Fprint(w, `{"data":[]}`)
					}
				case "/nodes/pve1/storage/" + store + "/upload":
					posts.Add(1)
					f, header, err := r.FormFile("filename")
					if err != nil {
						t.Error(err)
						http.Error(w, "upload", http.StatusBadRequest)
						return
					}
					defer f.Close()
					body, err := io.ReadAll(f)
					before, journalErr := repo.FindCatalogImport(ctx, serviceID, releaseID)
					if err != nil || string(body) != payload || journalErr != nil || before.State != media.Checking || !before.CatalogVerified() ||
						len(before.Attempts) != 1 || before.Attempts[0].Name != header.Filename || before.Attempts[0].TaskNodes != "pve1" ||
						before.ClusterKey != ca || before.StageVolume == "" || before.StageInode == "" {
						t.Errorf("upload was not preceded by verified copy journal: %+v %v", before, journalErr)
					}
					if !stoppedAbsent.Load() {
						filename.Store(header.Filename)
					}
					if loseReply {
						fmt.Fprint(w, `{"data":null}`)
					} else {
						fmt.Fprintf(w, `{"data":%q}`, task)
					}
				case "/nodes/pve1/tasks/" + task + "/status":
					exit := "OK"
					if stoppedAbsent.Load() {
						exit = "copy failed"
					}
					fmt.Fprintf(w, `{"data":{"status":"stopped","exitstatus":%q}}`, exit)
				case "/access/permissions":
					fmt.Fprintf(w, `{"data":{%q:{"Datastore.Audit":1,"Sys.Audit":1}}}`, r.URL.Query().Get("path"))
				case "/nodes/pve1/tasks":
					fmt.Fprint(w, `{"data":[]}`)
				case "/nodes":
					fmt.Fprint(w, `{"data":[{"node":"pve1","status":"online"}]}`)
				case "/nodes/pve1/version":
					fmt.Fprint(w, `{"data":{"version":"test","release":"test","repoid":"test"}}`)
				default:
					t.Errorf("unexpected PVE route %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{"_id": serviceID, "type": externalservice.TypeCloud,
				"config": pgdoc.M{"provider": "proxmox", "media": pgdoc.M{"offered": true, "storage": store, "stagingGiB": 1}}}); err != nil {
				t.Fatal(err)
			}
			esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New(""))
			es, err := esSvc.Get(ctx, serviceID)
			if err != nil {
				t.Fatal(err)
			}
			ps, err := pve.NewService(pve.Config{APIURL: server.URL, TokenID: "token", Secret: "secret"}, serviceID, "pc-")
			if err != nil {
				t.Fatal(err)
			}
			ps.WorkLocks = db
			ps.UploadHold = func(ctx context.Context) error { return repo.UploadHold(ctx, serviceID) }
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			h := &Handler{esSvc: esSvc, cloud: cloud.NewRepo(db), mediaRepo: repo, mediaDir: dir, audit: audit.NewService(audit.NewRepo(db), nil),
				pveFor: func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }}
			run, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			// The media package independently tests the fetch and verification.
			// Substitute its output here to exercise the real journal and upload.
			stage := func(ctx context.Context, id string, a media.URLStage) (media.Staged, *media.CatalogProvenance, func(context.Context) error, error) {
				// Both requests reach admission before either can insert. Only
				// one may reserve disk or write a staged file.
				if arrivals.Add(1) == 2 {
					close(admit)
				}
				select {
				case <-admit:
				case <-ctx.Done():
					return media.Staged{}, nil, nil, ctx.Err()
				}
				if mode == "ready" {
					cancel() // the operator left the page; the import still completes
				}
				root, volume, err := media.UploadVolume(a.Dir)
				if err != nil {
					return media.Staged{}, nil, nil, err
				}
				defer root.Close()
				f, err := root.OpenFile(a.Filename, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
				if err != nil {
					return media.Staged{}, nil, nil, err
				}
				keepOpen := false
				defer func() {
					if !keepOpen {
						f.Close()
					}
				}()
				if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					return media.Staged{}, nil, nil, err
				}
				fi, err := f.Stat()
				if err != nil {
					return media.Staged{}, nil, nil, err
				}
				inode := fmt.Sprintf("%x", fi.Sys().(*syscall.Stat_t).Ino)
				release, err := a.Reserve(ctx, volume, inode, int64(len(payload)))
				if err != nil {
					return media.Staged{}, nil, nil, errors.Join(err, root.Remove(a.Filename))
				}
				stagedCount.Add(1)
				if _, err := f.WriteString(payload); err != nil {
					return media.Staged{}, nil, nil, err
				}
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					return media.Staged{}, nil, nil, err
				}
				if mode == "interrupted stage" && stagedCount.Load() == 1 {
					row, err := repo.FindCatalogImport(ctx, serviceID, releaseID)
					if err != nil {
						return media.Staged{}, nil, nil, err
					}
					if err := h.withMediaLock(ctx, row.ID, func(context.Context) error { return nil }); err != nil {
						t.Errorf("catalog fetch holds a database session lock: %v", err)
					}
					h.recoverMedia(ctx, slog.Default(), "")
					if row, err := repo.Get(ctx, serviceID, "", row.ID); err != nil || row.StagingBytes == 0 || row.State != media.Fetching {
						t.Errorf("recovery released a live catalog download: %+v %v", row, err)
					}
					// Simulate process exit before file/row cleanup.
					return media.Staged{}, nil, nil, context.Canceled
				}
				if mode == "busy provider" {
					// Another upload holds the provider when this download ends.
					_, release, err := ps.LockImportUpload(ctx)
					if err != nil {
						return media.Staged{}, nil, nil, err
					}
					time.AfterFunc(time.Second, func() {
						if posts.Load() != 0 {
							t.Error("copied beside another upload")
						}
						release()
					})
				}
				keepOpen = true
				staged := media.Staged{File: f, Size: int64(len(payload)), SHA256: rawSum}
				return staged, &media.CatalogProvenance{ReleaseID: id, SourceURL: "https://pkg.opnsense.org/releases/26.7/OPNsense-26.7-dvd-amd64.iso.bz2",
						PackedSHA256: "95cafedda6d5b22ce832e249dc2309110fbee19f813ad78cf28bb3d387186bfb", LicenceRevision: "opnsense-core-26.7", SignatureVerified: true},
					func(_ context.Context) error {
						clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
						defer cancel()
						if err := f.Close(); err != nil {
							return err
						}
						root, _, err := media.UploadVolume(a.Dir)
						if err != nil {
							return err
						}
						defer root.Close()
						if err := media.RemoveURLStage(root, strings.TrimPrefix(a.Filename, "pc-iso-"), inode); err != nil {
							return err
						}
						return release(clean)
					}, nil
			}
			qualify := func(context.Context, *pve.Client, string) (string, error) { return "pve1", nil }
			type result struct {
				row    media.Row
				reused bool
				err    error
			}
			results := make(chan result, 2)
			if mode == "ready" {
				unsettled := media.Row{ID: pgdoc.NewID(), ServiceID: serviceID, ProjectID: "project", State: media.Checking, Source: media.URLSource}
				if err := repo.Insert(ctx, &unsettled); err != nil {
					t.Fatal(err)
				}
				var refused *httpx.HTTPError
				if _, _, err := h.importCatalogMedia(ctx, es, releaseID, "operator", stage, qualify); !errors.As(err, &refused) || refused.Status != http.StatusConflict || arrivals.Load() != 0 {
					t.Fatalf("download began beside an unsettled copy: %v, %d downloads", err, arrivals.Load())
				}
				if _, err := repo.Edit(ctx, serviceID, "project", unsettled.ID, func(r *media.Row) error { r.State = media.Failed; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "interrupted stage" {
				arrivals.Store(1) // release the test admission barrier after one request
				row, _, err := h.importCatalogMedia(run, es, releaseID, "operator", stage, qualify)
				if err == nil || posts.Load() != 0 {
					t.Fatalf("interrupted stage: %v, %d posts", err, posts.Load())
				}
				h.recoverMedia(ctx, slog.Default(), "")
				row, err = repo.Get(ctx, serviceID, "", row.ID)
				if err != nil || !row.CatalogRemovalEligible() || row.State != media.Failed || len(row.Attempts) != 0 {
					t.Fatalf("interrupted reservation not recovered: %+v %v", row, err)
				}
				if err := h.RemoveCatalogMedia(ctx, es, row.ID); err != nil || posts.Load() != 0 {
					t.Fatalf("clean interrupted import: %v", err)
				}
				if _, err := repo.Get(ctx, serviceID, "", row.ID); !errors.Is(err, media.ErrNotFound) {
					t.Fatalf("interrupted row still present: %v", err)
				}
				return
			}
			for range 2 {
				go func() {
					row, reused, err := h.importCatalogMedia(run, es, releaseID, "operator", stage, qualify)
					results <- result{row, reused, err}
				}()
			}
			fresh, duplicate := <-results, <-results
			if fresh.reused {
				fresh, duplicate = duplicate, fresh
			}
			row, reused, err := fresh.row, fresh.reused, fresh.err
			if duplicate.err != nil || !duplicate.reused || duplicate.row.ID != row.ID {
				t.Fatalf("concurrent duplicate admitted: %+v, new row %s", duplicate, row.ID)
			}
			want := media.Ready
			if loseReply {
				want = media.Checking
			}
			if mode == "stopped absent" {
				want = media.Failed
			}
			if err != nil || reused || posts.Load() != 1 || row.ProjectID != "" || row.State != want || row.StagingBytes != 0 ||
				row.AcceptedBy != "operator" || row.CustomerReady() || len(row.Attempts) != 1 || row.CatalogRemovalEligible() == loseReply {
				t.Fatalf("unexpected import: %+v, reused=%t, posts=%d, err=%v", row, reused, posts.Load(), err)
			}
			again, reused, err := h.importCatalogMedia(ctx, es, releaseID, "another", stage, qualify)
			if err != nil || !reused || again.ID != row.ID || again.State != want || posts.Load() != 1 || stagedCount.Load() != 1 {
				t.Fatalf("duplicate replayed import: %+v %t %v", again, reused, err)
			}
			rows, err := repo.ListCatalog(ctx, serviceID)
			if err != nil || len(rows) != 1 || len(visibleMediaCatalog(serviceID, rows)) != 0 {
				t.Fatalf("unexpected catalog rows: %+v, %v", rows, err)
			}
			if err := repo.Claim(ctx, serviceID, "", row.ID, "server", true); !errors.Is(err, media.ErrState) {
				t.Fatalf("claim before acknowledgement: %v", err)
			}
			if loseReply {
				if err := repo.UploadHold(ctx, serviceID); !errors.Is(err, media.ErrUploadHold) {
					t.Fatalf("missing fence after lost response: %v", err)
				}
				if err := h.RemoveCatalogMedia(ctx, es, row.ID); !errors.Is(err, media.ErrState) {
					t.Fatalf("removed uncertain catalog attempt: %v", err)
				}
				a := row.Attempts[0]
				in := MediaResolution{Attempt: a.Name, ClusterKey: row.ClusterKey, Backing: a.Backing, Outcome: "present", Actor: "operator"}
				state, err := h.ResolveMedia(ctx, es, row.ID, in)
				if err != nil || state != media.Ready || posts.Load() != 1 || repo.UploadHold(ctx, serviceID) != nil {
					t.Fatalf("lost response not recovered: %s %v", state, err)
				}
				if n, err := h.audit.Count(ctx, audit.Filter{ResourceID: row.ID, Action: "RESOLVE_ISO_COPY"}); err != nil || n != 1 {
					t.Fatalf("lost response recovery audit: %d %v", n, err)
				}
			}
			if mode == "stopped absent" {
				changedBacking.Store(true)
				if err := h.RemoveCatalogMedia(ctx, es, row.ID); !errors.Is(err, media.ErrState) {
					t.Fatalf("accepted absence on changed backing: %v", err)
				}
				changedBacking.Store(false)
				filename.Store(row.Attempts[0].Name)
				if err := h.RemoveCatalogMedia(ctx, es, row.ID); !errors.Is(err, media.ErrState) {
					t.Fatalf("removed journal after file appeared: %v", err)
				}
				filename.Store("")
				if err := h.RemoveCatalogMedia(ctx, es, row.ID); err != nil {
					t.Fatalf("remove settled absent import: %v", err)
				}
				stoppedAbsent.Store(false)
				fresh, reused, err := h.importCatalogMedia(ctx, es, releaseID, "operator", stage, qualify)
				if err != nil || reused || fresh.ID == row.ID || fresh.State != media.Ready || posts.Load() != 2 {
					t.Fatalf("fresh import after cleanup: %+v, reused=%t, posts=%d, err=%v", fresh, reused, posts.Load(), err)
				}
				return
			}
			row, err = repo.AcknowledgeCatalogLicence(ctx, serviceID, row.ID, "operator")
			if err != nil || len(visibleMediaCatalog(serviceID, []media.Row{row})) != 1 {
				t.Fatalf("acknowledged import did not become visible: %+v %v", row, err)
			}
			ps.Media, ps.MediaStore, ps.MediaProfiles = repo, store, pve.MediaProfiles{BIOS: true}
			ps.MediaOpen = func(context.Context) bool { return true }
			plan := &pve.MediaInstall{Profile: pve.MediaBIOS, Discs: []pve.InstallDisc{{ID: row.ID}}}
			_, _ = ps.InstallNodes(ctx, "project", "", plan) // placement subsequently checks S6
			if plan.Discs[0].Owner != "" || plan.Discs[0].Volume != row.Volume {
				t.Fatalf("install selector did not bind the acknowledged catalog copy: %+v", plan.Discs)
			}
			if mode != "ready" {
				return
			}
			legacy := row
			legacy.ID, legacy.Attempts = pgdoc.NewID(), nil // even matching provenance does not establish ownership
			if err := repo.Insert(ctx, &legacy); err != nil {
				t.Fatal(err)
			}
			if err := h.RemoveCatalogMedia(ctx, es, legacy.ID); !errors.Is(err, media.ErrState) {
				t.Fatalf("legacy row removal: %v", err)
			}
			for _, server := range []string{"project-a-server", "project-b-server"} {
				if err := repo.Claim(ctx, serviceID, "", row.ID, server, true); err != nil {
					t.Fatal(err)
				}
			}
			if err := repo.ReleaseExcept(ctx, serviceID, "project-a", "project-a-server", nil); err != nil {
				t.Fatal(err)
			}
			if err := h.RemoveCatalogMedia(ctx, es, row.ID); !errors.Is(err, media.ErrInUse) || deletes.Load() != 0 {
				t.Fatalf("removal with another project's claim: %v, deletes=%d", err, deletes.Load())
			}
			const last = "project-b-server"
			if err := repo.AttachIntent(ctx, serviceID, "", row.ID, last, "nonce", true); err != nil {
				t.Fatal(err)
			}
			if err := repo.ReleaseExcept(ctx, serviceID, "project-b", last, nil); !errors.Is(err, media.ErrState) {
				t.Fatalf("released an uncertain attachment: %v", err)
			}
			if err := repo.Ejected(ctx, serviceID, "project-b", last); err != nil {
				t.Fatal(err)
			}
			for _, block := range []*atomic.Bool{&changedBacking, &changedFile, &currentRef, &pendingRef} {
				block.Store(true)
				if err := h.RemoveCatalogMedia(ctx, es, row.ID); !errors.Is(err, media.ErrState) || deletes.Load() != 0 {
					t.Fatalf("removed without proving identity and no references: %v, deletes=%d", err, deletes.Load())
				}
				block.Store(false)
			}
			loseRemovalReadback.Store(true)
			if err := h.RemoveCatalogMedia(ctx, es, row.ID); !errors.Is(err, media.ErrState) || deletes.Load() != 1 {
				t.Fatalf("expected delete with lost readback: %v, deletes=%d", err, deletes.Load())
			}
			if remaining, err := repo.Get(ctx, serviceID, "", row.ID); err != nil || remaining.State != media.Deleting || remaining.Volume == "" {
				t.Fatalf("removal did not keep recovery journal: %+v, %v", remaining, err)
			}
			h.recoverMedia(ctx, slog.Default(), "")
			if _, err := repo.Get(ctx, serviceID, "", row.ID); !errors.Is(err, media.ErrNotFound) || deletes.Load() != 1 {
				t.Fatalf("recovery failed or repeated provider delete: %v, deletes=%d", err, deletes.Load())
			}
			if err := h.RemoveCatalogMedia(ctx, es, row.ID); !errors.Is(err, media.ErrNotFound) || deletes.Load() != 1 {
				t.Fatalf("removal replay: %v, deletes=%d", err, deletes.Load())
			}
		})
	}
}
