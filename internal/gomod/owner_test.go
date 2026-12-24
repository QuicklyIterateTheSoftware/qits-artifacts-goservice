package gomod

import (
	"strconv"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin/ownertest"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

// A module belongs to the repository that released its newest version
// (qits-5196). A release names it without the platform's prefix.
func TestAnotherRepositoryCannotPublishTheName(t *testing.T) {
	f := start(t, testkit.Options{})
	version := func(n int) string { return "v0.20261224." + strconv.Itoa(n) }
	ownertest.Run(t, f.env, ownertest.Kind{Type: "go", Name: "qits-integrations-golib", Free: "qits-other-golib", Noun: "Go module",
		Publish: func(name string, n int, bearer string) (int, string) {
			module := prefix + "/" + name
			url := f.env.URL + Mount + at(module, version(n))
			// The zip is asked for even when the .mod was refused: each file is held to the owner.
			res, _ := f.send("PUT", url+".mod", bearer, goMod(module))
			zip, body := f.send("PUT", url+".zip", bearer, moduleZip(module, version(n)))
			if res.StatusCode != zip.StatusCode {
				t.Errorf("%s %d: the .mod answers %d, the .zip %d", name, n, res.StatusCode, zip.StatusCode)
			}
			return zip.StatusCode, body
		},
		Stored: func(name string, n int) bool {
			mod, _ := f.get(at(prefix+"/"+name, version(n)) + ".mod")
			zip, _ := f.get(at(prefix+"/"+name, version(n)) + ".zip")
			return mod.StatusCode == 200 && zip.StatusCode == 200
		},
	})
}
