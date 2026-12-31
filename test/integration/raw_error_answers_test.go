//go:build integration

package integration

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// The answers of the PDF templates and of a price plan rule's clone never hold the text of the database driver, and the
// preview of a template reads no file and refuses sections without a bound.
func TestAdminAnswersHoldNoDatabaseError(t *testing.T) {
	db := freshPG(t)
	for col, doc := range map[string]pgdoc.M{
		"pdfTemplate":   {"_id": "tpl", "type": "INVOICE"},
		"pricePlan":     {"_id": "plan", "name": "Plan"},
		"pricePlanRule": {"_id": "rule", "name": "Rule", "timeUnit": "hour", "resourceType": "instance", "pricePlanId": "plan"},
	} {
		if _, err := db.C(col).InsertOne(t.Context(), doc); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(t.TempDir(), "marker")
	if err := os.WriteFile(file, []byte("file content"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(method, path, body string, want int, text string) {
		t.Helper()
		code, answer := pricePlanRuleChecksCall(t, db, method, path, body)
		if code != want || !strings.Contains(answer, text) || strings.Contains(answer, "SQLSTATE") || strings.Contains(answer, "file content") {
			t.Errorf("%s %s: %d %.300s, want %d with %q", method, path, code, answer, want, text)
		}
	}
	preview := "/admin/pdf-templates/tpl/preview"
	check(http.MethodPost, preview, "Hello {{customer.fullName}}", 200, "Hello John Smith")
	check(http.MethodPost, preview, "{{>"+file+"}}", 400, "cannot include")
	check(http.MethodPost, preview, strings.Repeat("{{#items}}", 13)+strings.Repeat("{{/items}}", 13), 400, "nested deeper")
	check(http.MethodGet, "/admin/pdf-templates/a%00", "", 404, "not found")
	check(http.MethodPost, "/admin/price-plan/rule/clone",
		`{"targetPricePlanId":"plan","rules":[{"ruleId":"rule","newName":"a\u0000b"}]}`, 400, "cannot be stored")
	defer unreadable(t, db, "pdfTemplate")()
	check(http.MethodGet, "/admin/pdf-templates/tpl", "", 500, `"message":"internal.error"`)
}
