package admin

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The bundled default templates load and mustache-render against the dummy data
// (the preview/revert legs' core), including sections ({{#items}}) and dotted names.
func TestPDFTemplateDefaultsRender(t *testing.T) {
	for _, tc := range []struct{ asset, typ, mustContain string }{
		{"templates/invoice-template.html", "INVOICE", "ACME Corporation Ltd."},
		{"templates/statement-template.html", "STATEMENT", "tms-1-prod-nwb-1"},
	} {
		raw, err := defaultPDFTemplates.ReadFile(tc.asset)
		if err != nil {
			t.Fatalf("%s: embed read: %v", tc.asset, err)
		}
		html, err := renderPDFTemplate(string(raw), pdfTemplateDummyData(tc.typ))
		if err != nil {
			t.Fatalf("%s: render: %v", tc.asset, err)
		}
		if !strings.Contains(html, tc.mustContain) {
			t.Errorf("%s: rendered HTML missing %q", tc.asset, tc.mustContain)
		}
	}
	// The STATEMENT dummy-data bug is kept: item2 has NO period.
	items := pdfTemplateDummyData("STATEMENT")["items"].([]map[string]any)
	if _, has := items[1]["period"]; has {
		t.Error("statement item2 must NOT carry a period (bug kept)")
	}
}

// A template of a request reads no file and has a bound on its work, also where it puts out nothing.
func TestPDFTemplateRenderLimits(t *testing.T) {
	file := filepath.Join(t.TempDir(), "marker")
	if err := os.WriteFile(file, []byte("file content"), 0o600); err != nil {
		t.Fatal(err)
	}
	nested := func(depth int, inner string) string {
		return strings.Repeat("{{#items}}", depth) + inner + strings.Repeat("{{/items}}", depth)
	}
	for name, body := range map[string]string{
		"a partial":              "{{>" + file + "}}",
		"a partial in a section": nested(1, "{{> "+file+" }}"),
		"sections 13 deep":       nested(13, ""),
		"sections 5 deep":        nested(5, ""),
		"inverted sections":      strings.Repeat("{{^none}}", 5) + strings.Repeat("{{/none}}", 5),
		"a name of many dots":    "{{a" + strings.Repeat(".a", 1000) + "}}",
		"much text":              nested(4, strings.Repeat("x", 1<<20)),
		"many empty tags":        nested(4, strings.Repeat("{{a}}", 100_000)),
	} {
		html, err := renderPDFTemplate(body, pdfTemplateDummyData("INVOICE"))
		var he *httpx.HTTPError
		if html != "" || !errors.As(err, &he) || he.Status != http.StatusBadRequest {
			t.Errorf("%s: %d bytes, %v, want a 400", name, len(html), err)
		}
	}
	if html, err := renderPDFTemplate(nested(4, "x"), pdfTemplateDummyData("INVOICE")); err != nil || len(html) != 81 {
		t.Errorf("sections 4 deep: %d bytes, %v, want 81", len(html), err)
	}
	image := strings.Repeat("A", 15<<20) // a template with its images inside
	if html, err := renderPDFTemplate(image, pdfTemplateDummyData("INVOICE")); err != nil || html != image {
		t.Errorf("a template of 15 MiB: %d bytes, %v", len(html), err)
	}
	if html, err := renderPDFTemplate("{{#items}}", nil); err != nil || !strings.HasPrefix(html, "Template validation error: ") {
		t.Errorf("a section without an end: %q, %v", html, err)
	}
}
