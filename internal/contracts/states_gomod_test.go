package contracts_test

import (
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The Go module states. A module is published as the qits CLI publishes
// it: PUT of the .mod, then PUT of the .zip.
//
// The module paths start with qits.localhost: the Java service was recorded
// with QITS_DOMAIN=localhost, and the params in golden-masters/index.json
// hold that prefix. The test service must use the same domain if it checks
// the prefix of a module path.

const (
	stGoModule       = "qits.localhost/contract-module"
	stGoAbsentModule = "qits.localhost/contract-absent-module"
	// Its go.mod is published and its zip is not.
	stGoZiplessModule = "qits.localhost/contract-zipless-module"
	// The calver 2100.101.10101 as Go writes it.
	stGoVersion = "v0.21000101.10101"
)

// fxGoMod is the go.mod of a contract module.
func fxGoMod(module string) string {
	return "module " + module + "\n\ngo 1.24\n"
}

// fxGoModuleZip is the zip of a contract module at stGoVersion: its go.mod
// and one source file.
func fxGoModuleZip(module string) []byte {
	prefix := module + "@" + stGoVersion + "/"
	return fxGoZip([]fxZipFile{
		{Name: prefix + "go.mod", Content: fxGoMod(module)},
		{Name: prefix + "contract.go", Content: "package contract\n"},
	})
}

func init() {
	stRegister("a go module published at a version", func() map[string]string { return stGoParams(stGoModule) }, func(c *states.Context) error {
		if err := stPublishGoMod(c, stGoModule); err != nil {
			return err
		}
		return stExpect(c, states.Request{
			Method:      "PUT",
			Path:        stGoBase(stGoModule) + ".zip",
			ContentType: "application/zip",
			Body:        fxGoModuleZip(stGoModule),
		}, 201)
	})
	stRegister("no go module with the given path", func() map[string]string { return stGoParams(stGoAbsentModule) }, nil)
	stRegister("a go module version with its go.mod published and no zip yet", func() map[string]string { return stGoParams(stGoZiplessModule) }, func(c *states.Context) error {
		return stPublishGoMod(c, stGoZiplessModule)
	})
}

func stGoParams(module string) map[string]string {
	return map[string]string{"module": module, "version": stGoVersion}
}

func stGoBase(module string) string {
	return "/artifacts/go/" + stRepoGo + "/" + module + "/@v/" + stGoVersion
}

func stPublishGoMod(c *states.Context, module string) error {
	return stExpect(c, states.Request{
		Method:      "PUT",
		Path:        stGoBase(module) + ".mod",
		ContentType: "text/plain; charset=utf-8",
		Body:        []byte(fxGoMod(module)),
	}, 201)
}
