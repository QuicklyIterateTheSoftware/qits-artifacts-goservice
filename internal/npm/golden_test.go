package npm

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// The golden masters of the Java service for the npm routes, replayed. The
// files in testdata are copies of
// qits-artifacts-service/golden-masters/{an-npm-package-published-at-a-version,
// no-npm-package-with-the-given-name}; putNpmPackage.request.json is the
// request body index.json records for putNpmPackage.

// The fixture builder must give the bytes of the Java fixture: the frozen
// digests depend on it.
func TestContractTarballEqualsTheJavaFixture(t *testing.T) {
	var request struct {
		Attachments map[string]struct {
			Data string `json:"data"`
		} `json:"_attachments"`
	}
	if err := json.Unmarshal(testdata(t, "putNpmPackage.request.json"), &request); err != nil {
		t.Fatal(err)
	}
	want := request.Attachments["contract-absent-package-2100.1.0.tgz"].Data
	if got := base64.StdEncoding.EncodeToString(contractTarball("contract-absent-package", "2100.1.0")); got != want {
		t.Fatalf("the fixture tarball differs from the Java one")
	}
	if got := doc("contract-absent-package", "2100.1.0").String(); got != string(testdata(t, "putNpmPackage.request.json")) {
		t.Errorf("the fixture document differs from the recorded request:\n%s", got)
	}
}

func TestGoldenNoNpmPackageWithTheGivenName(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	if res, _ := c.get("/npm/contract-absent-package"); res.StatusCode != 404 {
		t.Errorf("getNpmPackument: %d", res.StatusCode)
	}
	if res := c.head("/npm/contract-absent-package/-/contract-absent-package-2100.1.0.tgz"); res.StatusCode != 404 {
		t.Errorf("headNpmTarball: %d", res.StatusCode)
	}
	res, body := c.do("PUT", Mount+"/npm/contract-absent-package", c.ci, string(testdata(t, "putNpmPackage.request.json")), "Content-Type", "application/json")
	if res.StatusCode != 201 || pretty(t, body) != string(testdata(t, "putNpmPackage.json")) {
		t.Errorf("putNpmPackage: %d %s", res.StatusCode, body)
	}
	if body != `{"ok":true,"id":"contract-absent-package"}` || res.Header.Get("Content-Type") != jsonType || res.Header.Get("Location") != "" {
		t.Errorf("putNpmPackage on the wire: %q %v", body, res.Header)
	}
}

func TestGoldenAnNpmPackagePublishedAtAVersion(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	c.mustPublish(doc("contract-package", "2100.1.0"))

	// getNpmPackument: dist.tarball is volatile (blanked in the file).
	res, body := c.get("/npm/contract-package")
	tarball := c.env.URL + Mount + "/npm/contract-package/-/contract-package-2100.1.0.tgz"
	if !strings.Contains(body, `"tarball":"`+tarball+`"`) {
		t.Fatalf("no absolute tarball url %s in %s", tarball, body)
	}
	frozen := strings.Replace(body, tarball, "", 1)
	if res.StatusCode != 200 || pretty(t, frozen) != string(testdata(t, "getNpmPackument.json")) {
		t.Errorf("getNpmPackument: %d\n%s", res.StatusCode, pretty(t, frozen))
	}
	if res.Header.Get("Content-Type") != jsonType || res.Header.Get("Content-Length") == "" {
		t.Errorf("getNpmPackument headers: %v", res.Header)
	}
	// headNpmTarball: Content-Length 2071.
	if res := c.head("/npm/contract-package/-/contract-package-2100.1.0.tgz"); res.StatusCode != 200 || res.Header.Get("Content-Length") != "2071" {
		t.Errorf("headNpmTarball: %d %v", res.StatusCode, res.Header)
	}
	// putNpmDistTag, with the body the golden master records, and with the
	// bare text the CLI pact sends.
	res, body = c.putTag("contract-package", "main", `"2100.1.0"`)
	if res.StatusCode != 200 || pretty(t, body) != string(testdata(t, "putNpmDistTag.json")) || res.Header.Get("Content-Type") != jsonType {
		t.Errorf("putNpmDistTag: %d %s", res.StatusCode, body)
	}
	if res, body := c.putTag("contract-package", "main", `2100.1.0`); res.StatusCode != 200 || body != `{"latest":"2100.1.0","main":"2100.1.0"}` {
		t.Errorf("putNpmDistTag with bare text: %d %s", res.StatusCode, body)
	}
}

// The explorer's golden masters for the scoped package: the figures come
// from this package's Go API (the explorer family writes the JSON).
func TestGoldenScopedPackageThroughTheGoAPI(t *testing.T) {
	c := newClient(t, start(t, nil, nil))
	const name = "@contract/contract-scoped"
	c.mustPublish(doc(name, "2100.1.0"))
	c.mustPublish(doc(name, "2100.2.0"))
	if res, body := c.putTag(name, "main", `"2100.2.0"`); res.StatusCode != 200 {
		t.Fatalf("dist-tag: %d %s", res.StatusCode, body)
	}
	ctx := t.Context()

	var wantPackages struct {
		Packages []struct {
			Name         string  `json:"name"`
			VersionCount int64   `json:"versionCount"`
			Latest       *string `json:"latest"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(testdata(t, "listNpmPackages.json"), &wantPackages); err != nil {
		t.Fatal(err)
	}
	packages, err := Packages(ctx, c.env.Pool, "npm")
	if err != nil || len(packages) != 1 {
		t.Fatalf("Packages: %+v %v", packages, err)
	}
	want := wantPackages.Packages[0]
	if got := packages[0]; got.Name != want.Name || got.VersionCount != want.VersionCount || got.Latest == nil || *got.Latest != *want.Latest {
		t.Errorf("Packages: %+v, want %+v", got, want)
	}

	var wantVersions struct {
		Versions []struct {
			Version          string   `json:"version"`
			TarballSizeBytes int64    `json:"tarballSizeBytes"`
			DistTags         []string `json:"distTags"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(testdata(t, "listNpmVersionSummaries.json"), &wantVersions); err != nil {
		t.Fatal(err)
	}
	versions, err := Versions(ctx, c.env.Pool, "npm", name)
	if err != nil || len(versions) != len(wantVersions.Versions) {
		t.Fatalf("Versions: %+v %v", versions, err)
	}
	tags, err := DistTags(ctx, c.env.Pool, "npm", name)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range wantVersions.Versions {
		got := versions[i]
		naming := []string{}
		for _, tag := range tags {
			if tag.Version == got.Version {
				naming = append(naming, tag.Tag)
			}
		}
		if got.Version != want.Version || got.SizeBytes != want.TarballSizeBytes || got.AccessedAt != nil ||
			strings.Join(naming, ",") != strings.Join(want.DistTags, ",") || got.PublishedAt.IsZero() || got.PublishedBy != "ci-run-1" {
			t.Errorf("version %d: %+v tags %v, want %+v", i, got, naming, want)
		}
	}
}
