package client

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestJudgeAccess(t *testing.T) {
	const all, some, bucket = `"arn:aws:s3:::b/*"`, `"arn:aws:s3:::b/pub/*"`, `"arn:aws:s3:::b"`
	allow := func(principal, action, resource string) string {
		return `{"Sid":"x","Effect":"Allow","Principal":` + principal + `,"Action":` + action + `,"Resource":` + resource + `}`
	}
	deny := func(rest string) string { return `{"Effect":"Deny","Principal":"*",` + rest + `}` }
	open := allow(`"*"`, `"s3:GetObject"`, all)
	listed := make([]string, len(accessActions))
	for i, a := range accessActions {
		listed[i] = a.name
	}
	listedJSON, _ := json.Marshal(listed)
	denyListed := deny(`"Action":` + string(listedJSON) + `,"Resource":[` + bucket + `,` + all + `]`)
	for _, tc := range []struct {
		name, stmts, want string // state read list write
	}{
		{"no policy", ``, "private no no no"},
		{"everybody reads", open, "public yes no no"},
		{"AWS star", allow(`{"AWS":"*"}`, `"s3:GetObject"`, all), "public yes no no"},
		{"star in a list", allow(`{"AWS":["u1","*"]}`, `["s3:GetObject"]`, `[`+all+`]`), "public yes no no"},
		{"one folder", allow(`"*"`, `"s3:GetObject"`, some), "public yes no no"},
		{"any resource", allow(`"*"`, `"s3:GetObject"`, `"*"`), "public yes no no"},
		{"bucket pattern", allow(`"*"`, `"s3:GetObject"`, `"arn:aws:s3:::?*"`), "public yes no no"},
		{"list only", allow(`"*"`, `"s3:ListBucket"`, bucket), "public no yes no"},
		{"write only", allow(`"*"`, `"s3:PutObject"`, all), "public no no yes"},
		{"delete only", allow(`"*"`, `"s3:DeleteObject"`, all), "public no no yes"},
		{"policy only", allow(`"*"`, `"s3:PutBucketPolicy"`, bucket), "public no no yes"},
		{"everything", allow(`"*"`, `"s3:*"`, `[`+bucket+`,`+all+`]`), "public yes yes yes"},
		{"action pattern, any case", allow(`"*"`, `"S3:get*"`, all), "public yes no no"},
		{"another action", allow(`"*"`, `"s3:GetBucketLocation"`, bucket), "custom no no no"},
		{"action pattern on the bucket", allow(`"*"`, `"s3:Get*"`, bucket), "custom no no no"},
		{"every action but the listed", allow(`"*"`, `"s3:*"`, `[`+bucket+`,`+all+`]`) + `,` + denyListed, "custom no no no"},
		{"NotAction, the listed denied", `{"Effect":"Allow","Principal":"*","NotAction":"s3:PutObject","Resource":` + bucket + `},` + denyListed, "custom no no no"},
		{"the account without a name", allow(`{"AWS":"arn:aws:iam:::root"}`, `"s3:GetObject"`, all), "custom maybe no no"},
		{"an account", allow(`{"AWS":"arn:aws:iam::a1:root"}`, `"s3:GetObject"`, all), "private no no no"},
		{"another bucket", allow(`"*"`, `"s3:*"`, `["arn:aws:s3:::bb","arn:aws:s3:::bb/*","arn:aws:s3:::a*"]`), "private no no no"},
		{"one key", allow(`{"AWS":["arn:aws:iam:::user/p1-app"]}`, `"s3:*"`, all), "private no no no"},
		{"a key called anonymous", allow(`{"AWS":["arn:aws:iam:::user/p1-anonymous"]}`, `"s3:*"`, all), "private no no no"},
		{"the user anonymous", allow(`{"AWS":["arn:aws:iam:::user/anonymous"]}`, `"s3:GetObject"`, all), "custom maybe no no"},
		{"pattern in the principal", allow(`{"AWS":"arn:aws:iam::*:root"}`, `"s3:GetObject"`, all), "custom maybe no no"},
		{"empty principal", allow(`{"AWS":""}`, `"s3:GetObject"`, all), "custom maybe no no"},
		{"other principal type", allow(`{"Federated":"*"}`, `"s3:GetObject"`, all), "custom maybe no no"},
		{"resource variable", allow(`"*"`, `"s3:GetObject"`, `"arn:aws:s3:::${aws:username}/*"`), "custom maybe no no"},
		{"condition", `{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":` + all + `,"Condition":{"IpAddress":{"aws:SourceIp":"0.0.0.0/0"}}}`, "custom maybe no no"},
		{"condition for one key", `{"Effect":"Allow","Principal":{"AWS":"u1"},"Action":"s3:GetObject","Resource":` + all + `,"Condition":{"Bool":{"aws:SecureTransport":"true"}}}`, "private no no no"},
		{"empty condition", `{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":` + all + `,"Condition":{}}`, "public yes no no"},
		{"NotPrincipal", `{"Effect":"Allow","NotPrincipal":{"AWS":"u1"},"Action":"s3:GetObject","Resource":` + all + `}`, "custom maybe no no"},
		{"NotAction", `{"Effect":"Allow","Principal":"*","NotAction":"s3:PutObject","Resource":` + bucket + `}`, "custom no maybe maybe"},
		{"NotResource", `{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","NotResource":` + some + `}`, "custom maybe no no"},
		{"unknown key", `{"Effect":"Allow","Principal":{"AWS":"u1"},"principal":"*","Action":"s3:GetObject","Resource":` + all + `}`, "custom maybe no no"},
		{"not a statement", `7`, "custom maybe maybe maybe"},
		{"our Sid opens nothing by itself", `{"Sid":"` + sidPublicRead + `","Effect":"Allow","Principal":{"AWS":"u1"},"Action":"s3:GetObject","Resource":` + all + `}`, "private no no no"},
		{"our grant Sid hides nothing", `{"Sid":"` + sidGrantPrefix + `u1","Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":` + all + `}`, "public yes no no"},
		{"denied again", open + `,` + deny(`"Action":"s3:*","Resource":`+all), "private no no no"},
		{"other actions denied", open + `,` + deny(`"Action":"s3:PutObject","Resource":`+all), "public yes no no"},
		{"one folder denied", open + `,` + deny(`"Action":"s3:GetObject","Resource":`+some), "custom maybe no no"},
		{"denied on a condition", open + `,` + deny(`"Action":"s3:*","Resource":`+all+`,"Condition":{"Bool":{"aws:SecureTransport":"false"}}`), "custom maybe no no"},
		{"denied for one key", open + `,{"Effect":"Deny","Principal":{"AWS":"u1"},"Action":"s3:*","Resource":` + all + `}`, "public yes no no"},
	} {
		var doc policyDoc
		if err := json.Unmarshal([]byte(`{"Statement":[`+tc.stmts+`]}`), &doc); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		a := judgeAccess("b", doc.Statement)
		if got := strings.Join([]string{a.State, a.Read, a.List, a.Write}, " "); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
		if a.Public() && len(a.Statements) == 0 {
			t.Errorf("%s: no statement named", tc.name)
		}
	}
	// Ceph keeps a policy with one statement and no list as it was put.
	var short policyDoc
	if err := json.Unmarshal([]byte(`{"Statement":`+open+`}`), &short); err != nil || !judgeAccess("b", short.Statement).Public() {
		t.Errorf("one statement without a list: %v", err)
	}
}

// aclGateway is fakeGateway with a bucket ACL, which a canned ACL resets, and a policy that can refuse to change.
type aclGateway struct {
	fakeGateway
	public, stuck, denied bool
}

func (g *aclGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch q := r.URL.Query(); {
	case g.denied:
		w.WriteHeader(http.StatusForbidden)
	case q.Has("acl") && r.Method == http.MethodPut:
		g.public = r.Header.Get("X-Amz-Acl") == "public-read"
	case q.Has("acl") && g.public:
		_, _ = io.WriteString(w, `<AccessControlPolicy><AccessControlList><Grant><Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="Group"><URI>http://acs.amazonaws.com/groups/global/AllUsers</URI></Grantee><Permission>READ</Permission></Grant></AccessControlList></AccessControlPolicy>`)
	case g.stuck && q.Has("policy") && r.Method != http.MethodGet:
		w.WriteHeader(http.StatusNoContent)
	default:
		g.fakeGateway.ServeHTTP(w, r)
	}
}

func TestSetBucketReadJudgesTheWholePolicy(t *testing.T) {
	ctx := t.Context()
	const everybody = `{"Sid":"Everybody","Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::b/*"}`
	const kept = `{"Sid":"ProxCloudGrant-u1","Effect":"Allow","Principal":{"AWS":["arn:aws:iam:::user/u1"]},"Action":["s3:ListBucket"],"Resource":["arn:aws:s3:::b"]},` +
		`{"Sid":"NoHTTP","Effect":"Deny","Principal":"*","Action":"s3:*","Resource":"arn:aws:s3:::b/*","Condition":{"Bool":{"aws:SecureTransport":"false"}}}`
	g := &aclGateway{public: true}
	g.policy = `{"Version":"2012-10-17","Statement":[` + everybody + `,` + kept + `,{"Effect":"Allow","NotPrincipal":{"AWS":"u2"},"Action":"s3:PutObject","Resource":"*"},` +
		`{"Sid":"MyAccount","Effect":"Allow","Principal":{"AWS":"arn:aws:iam:::root"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::b/*"}]}`
	b := gatewayClient(t, g, "")

	a, err := b.BucketAccess(ctx, "b")
	if err != nil || a.State != AccessCustom || a.List != "maybe" || len(a.Statements) != 4 {
		t.Fatalf("before: %+v %v", a, err)
	}
	g.stuck = true
	if err := b.SetBucketRead(ctx, "b", ""); !errors.Is(err, ErrBucketStillPublic) || !strings.Contains(err.Error(), "Everybody") {
		t.Fatalf("a policy that did not change: %v", err)
	}
	g.stuck = false
	if err := b.SetBucketRead(ctx, "b", ""); err != nil {
		t.Fatal(err)
	}
	var doc policyDoc
	if err := json.Unmarshal([]byte(g.policy), &doc); err != nil || strings.Join(sids(&doc), ",") != "ProxCloudGrant-u1,NoHTTP" || g.public {
		t.Fatalf("after private: %s, public ACL %t, %v", g.policy, g.public, err)
	}
	g.policy = `{"Version":"2012-10-17","Statement":[` + everybody + `,` + kept + `]}`
	if err := b.SetBucketRead(ctx, "b", "public-read"); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"Everybody", "ProxCloudGrant-u1", "NoHTTP", sidPublicRead} {
		if !strings.Contains(g.policy, `"`+sid+`"`) {
			t.Errorf("public dropped %s: %s", sid, g.policy)
		}
	}
	g.denied = true
	if _, err := b.BucketAccess(ctx, "b"); err == nil {
		t.Error("a store that refuses the read must be an error")
	}
}
