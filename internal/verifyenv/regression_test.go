package verifyenv

import (
	"strings"
	"testing"
)

func TestRegressionDiff(t *testing.T) {
	goFail := `{"Action":"fail","Package":"p","Test":"TestOld"}`
	vitest := `{"numFailedTests":1,"testResults":[{"name":"a.ts","assertionResults":[{"fullName":"suite old","status":"failed"}]}]}`
	if pass, msg := RegressionDiff("", goFail, "", ""); pass || !strings.Contains(msg, `new regressions: ["p::TestOld"]`) {
		t.Fatal(msg)
	}
	long := strings.Repeat(`{"Action":"run","Package":"p","Test":"TestOther"}`+"\n", 100) + goFail
	if pass, msg := RegressionDiff(strings.Replace(vitest, "a.ts", "/before/a.ts", 1), strings.Replace(vitest, "a.ts", "/after/a.ts", 1), "/before", "/after"); !pass {
		t.Fatal(msg)
	}
	for _, pair := range [][2]string{{goFail, FailureExcerpt(long, 0)}, {vitest, vitest}} {
		if pass, msg := RegressionDiff(pair[0], pair[1], "", ""); !pass || !strings.Contains(msg, "pre-existing") {
			t.Fatal(msg)
		}
	}
	for _, after := range []string{goFail + "\n" + strings.Replace(goFail, "Old", "New", 1), strings.Replace(vitest, "old", "New", 1)} {
		before := goFail
		if strings.Contains(after, "suite") {
			before = vitest
		}
		if pass, msg := RegressionDiff(before, after, "", ""); pass || !strings.Contains(msg, "New") {
			t.Fatal(msg)
		}
	}
	for _, after := range []string{"FAIL", goFail + "\n...(truncated)", vitest, goFail + "\n" + `{"Action":"fail","Package":"other"}`} {
		if pass, msg := RegressionDiff(goFail, after, "", ""); pass || msg != "" {
			t.Fatal(after, msg)
		}
	}
}
