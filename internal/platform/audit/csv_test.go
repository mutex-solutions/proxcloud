package audit

import "testing"

func TestCSVFieldIsNoFormula(t *testing.T) {
	for in, want := range map[string]string{
		"=1+1": "'=1+1", "+1": "'+1", "-1": "'-1", "@SUM(1)": "'@SUM(1)", "\t=1": "'\t=1", "\r=1": "\"'\r=1\"",
		"=A1,B1": `"'=A1,B1"`, `="x"`: `"'=""x"""`,
		"": "", "plain": "plain", "a=b": "a=b", "a,b": `"a,b"`, `a"b`: `"a""b"`,
	} {
		if got := CSVField(in); got != want {
			t.Errorf("CSVField(%q) = %q, want %q", in, got, want)
		}
	}
}
