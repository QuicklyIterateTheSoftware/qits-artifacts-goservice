package gomod

import (
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// One wrong .mod answer from the Java service (a 200 with other bytes) is not
// stored: the next copy, once Java answers well again, succeeds.
func TestOneBadModAnswerDoesNotStickToTheVersion(t *testing.T) {
	java := newFakeJava()
	f := start(t, testkit.Options{Java: java})
	m := prefix + "/poison"
	old := oldVersion(m, "v1.0.0")
	java.add(old)
	modPath := Mount + at(m, "v1.0.0") + ".mod"
	// Java declares the real digest and sends other bytes, once.
	java.set(modPath, javaDoc{body: []byte("<html>temporarily unavailable</html>\n"), contentType: "text/plain; charset=utf-8", etag: `"` + sha(old.mod) + `"`})
	res, body := f.get(at(m, "v1.0.0") + ".mod")
	if res.StatusCode == 200 {
		t.Fatalf("read while Java sends a wrong .mod: %d %q", res.StatusCode, body)
	}
	versions, err := ListVersions(t.Context(), f.env.Pool, "go")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range versions {
		if v.Module == m && len(v.Files) > 0 {
			t.Fatalf("the failed copy stored files: %+v", v.Files)
		}
	}
	java.add(old) // Java answers well again
	res, body = f.get(at(m, "v1.0.0") + ".zip")
	if res.StatusCode != 200 {
		t.Fatalf("read after Java is well again: %d %q", res.StatusCode, body)
	}
}
