package contracts_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The builders of the fixture bytes, and the tests that hold the fixtures
// to what the Java service recorded.
//
// The golden masters record digests, lengths and sizes of these bytes. So
// every builder here makes the same bytes as its Java twin in
// ProviderStates.java, and no builder uses a library whose output can change
// (archive/tar, compress/gzip and compress/flate write other bytes than the
// Java libraries).

// fxSHA256 is the sha256 of b in hex.
func fxSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// fxTarGz packs text files as fxTar does and gzips them with fxStoredGzip.
func fxTarGz(files map[string]string) []byte {
	return fxStoredGzip(fxTarText(files))
}

// fxTarGzBytes is fxTarGz for a bundle that holds a binary file.
func fxTarGzBytes(files map[string][]byte) []byte {
	return fxStoredGzip(fxTar(files))
}

// fxTarText is fxTar of text files.
func fxTarText(files map[string]string) []byte {
	b := make(map[string][]byte, len(files))
	for name, text := range files {
		b[name] = []byte(text)
	}
	return fxTar(b)
}

// fxTar writes a tar exactly as TarArchiveOutputStream of commons-compress
// 1.28.0 writes it for ProviderStates.tarBytes: entries sorted by name,
// mode 0644, uid and gid 0, mtime 0, no owner names, ustar magic, two zero
// blocks at the end and no further padding. A name of 100 bytes or more
// gets a PAX header entry before it (LONGFILE_POSIX), and its own header
// keeps the first 100 bytes of the name.
func fxTar(files map[string][]byte) []byte {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var out bytes.Buffer
	for _, name := range names {
		content := files[name]
		if len(name) >= 100 {
			pax := fxPaxRecord("path", name)
			out.Write(fxTarHeader(fxPaxName(name), 0o100644, len(pax), 'x'))
			out.Write(fxTarPad(pax))
		}
		out.Write(fxTarHeader(name, 0o644, len(content), '0'))
		out.Write(fxTarPad(content))
	}
	out.Write(make([]byte, 1024))
	return out.Bytes()
}

// fxTarHeader is one 512-byte header. Numbers are octal digits with a
// space at the end, as commons-compress writes them. The checksum is six
// digits, a NUL and a space.
func fxTarHeader(name string, mode, size int, typeflag byte) []byte {
	h := make([]byte, 512)
	if len(name) > 100 {
		name = name[:100]
	}
	copy(h[0:100], name)
	copy(h[100:108], fmt.Sprintf("%07o ", mode))
	copy(h[108:116], "0000000 ") // uid
	copy(h[116:124], "0000000 ") // gid
	copy(h[124:136], fmt.Sprintf("%011o ", size))
	copy(h[136:148], "00000000000 ") // mtime 0
	copy(h[148:156], "        ")     // the checksum counts as spaces
	h[156] = typeflag
	copy(h[257:265], "ustar\x0000")
	copy(h[329:337], "0000000 ") // device major
	copy(h[337:345], "0000000 ") // device minor
	sum := 0
	for _, b := range h {
		sum += int(b)
	}
	copy(h[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return h
}

// fxTarPad fills the content with zeros up to the next 512-byte block.
func fxTarPad(content []byte) []byte {
	padded := append([]byte{}, content...)
	if rest := len(padded) % 512; rest != 0 {
		padded = append(padded, make([]byte, 512-rest)...)
	}
	return padded
}

// fxPaxName is the name of the PAX header entry of a long name:
// "./PaxHeaders.X/" and the name with every "/" and "\" replaced by "_",
// cut to 99 bytes.
func fxPaxName(name string) string {
	stripped := make([]byte, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i] & 0x7f
		if c == 0 || c == '/' || c == '\\' {
			c = '_'
		}
		stripped[i] = c
	}
	pax := "./PaxHeaders.X/" + string(stripped)
	if len(pax) >= 100 {
		pax = pax[:99]
	}
	return pax
}

// fxPaxRecord is one PAX record: "<length> <key>=<value>\n", where the
// length counts the whole record, its own digits too.
func fxPaxRecord(key, value string) []byte {
	length := len(key) + len(value) + 3 // the space, "=" and the newline
	record := ""
	for {
		record = strconv.Itoa(length) + " " + key + "=" + value + "\n"
		if len(record) == length {
			return []byte(record)
		}
		length = len(record)
	}
}

// fxStoredGzip is a gzip of data with stored (not compressed) deflate
// blocks: the fixed header 1f 8b 08 00 00 00 00 00 00 ff, blocks of at most
// 65535 bytes, the CRC-32 and the length. Stored blocks have one encoding
// only, so the bytes are the same on every machine.
func fxStoredGzip(data []byte) []byte {
	var out bytes.Buffer
	out.Write([]byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff})
	offset := 0
	for {
		length := len(data) - offset
		if length > 0xffff {
			length = 0xffff
		}
		last := byte(0)
		if offset+length == len(data) {
			last = 1
		}
		out.WriteByte(last)
		out.WriteByte(byte(length))
		out.WriteByte(byte(length >> 8))
		out.WriteByte(byte(^length))
		out.WriteByte(byte(^length >> 8))
		out.Write(data[offset : offset+length])
		offset += length
		if offset >= len(data) {
			break
		}
	}
	var tail [8]byte
	binary.LittleEndian.PutUint32(tail[0:4], crc32.ChecksumIEEE(data))
	binary.LittleEndian.PutUint32(tail[4:8], uint32(len(data)))
	out.Write(tail[:])
	return out.Bytes()
}

// fxContractPng is a 33-byte PNG start: the signature and an IHDR chunk of
// a 1x1 RGBA image, with the salt where the CRC is. Each salt gives another
// blob id.
func fxContractPng(salt uint32) []byte {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	png = binary.BigEndian.AppendUint32(png, 13)
	png = append(png, "IHDR"...)
	png = binary.BigEndian.AppendUint32(png, 1)
	png = binary.BigEndian.AppendUint32(png, 1)
	png = append(png, 8, 6, 0, 0, 0)
	return binary.BigEndian.AppendUint32(png, salt)
}

// fxZipFile is one file of fxGoZip.
type fxZipFile struct {
	Name    string
	Content string
}

// fxDeflated has the deflate stream that the zlib of the JVM writes for
// each file content of the Go module zips. compress/flate of Go writes
// other bytes for the same content (a stored block), so the streams are
// kept here as recorded from the Java class. TestFixturesGoZip proves that
// each stream inflates to its content, and that the zip built from them is
// the putGoModuleZip body in golden-masters/index.json.
var fxDeflated = map[string]string{
	"module qits.localhost/contract-module\n\ngo 1.24\n":         "cbcd4f29cd495528cc2c29d6cbc94f4eccc9c82f2ed14fcecf2b294a4c2ed1cd054b7371a5e72b18ea1999700100",
	"module qits.localhost/contract-zipless-module\n\ngo 1.24\n": "cbcd4f29cd495528cc2c29d6cbc94f4eccc9c82f2ed14fcecf2b294a4c2ed1adca2cc8492d2ed6cd052be3e24acf5730d43332e10200",
	"module qits.localhost/contract-absent-module\n\ngo 1.24\n":  "cbcd4f29cd495528cc2c29d6cbc94f4eccc9c82f2ed14fcecf2b294a4c2ed14d4c2a4ecd2bd1cd05abe2e24acf5730d43332e10200",
	"package contract\n": "2b484cce4e4c4f5548cecf2b294a4c2ee10200",
}

// fxGoZip writes a zip exactly as java.util.zip.ZipOutputStream writes it
// for ProviderStates.goZip: the files in the given order, deflated, with a
// data descriptor after each file (flag bit 3), the UTF-8 flag (bit 11),
// the DOS time 2100-01-01 00:00 and no extra field.
func fxGoZip(files []fxZipFile) []byte {
	const (
		version = 20
		flags   = 0x0808
		deflate = 8
		dosTime = 0
		dosDate = (2100-1980)<<9 | 1<<5 | 1
	)
	le := binary.LittleEndian
	var out, directory bytes.Buffer
	for _, f := range files {
		stream, known := fxDeflated[f.Content]
		if !known {
			panic("contracts: no recorded deflate stream for " + strconv.Quote(f.Content))
		}
		packed, err := hex.DecodeString(stream)
		if err != nil {
			panic(err)
		}
		offset := out.Len()
		crc := crc32.ChecksumIEEE([]byte(f.Content))

		local := []byte("PK\x03\x04")
		local = le.AppendUint16(local, version)
		local = le.AppendUint16(local, flags)
		local = le.AppendUint16(local, deflate)
		local = le.AppendUint16(local, dosTime)
		local = le.AppendUint16(local, dosDate)
		local = append(local, make([]byte, 12)...) // CRC and sizes follow in the data descriptor
		local = le.AppendUint16(local, uint16(len(f.Name)))
		local = le.AppendUint16(local, 0)
		out.Write(local)
		out.WriteString(f.Name)
		out.Write(packed)

		descriptor := []byte("PK\x07\x08")
		descriptor = le.AppendUint32(descriptor, crc)
		descriptor = le.AppendUint32(descriptor, uint32(len(packed)))
		descriptor = le.AppendUint32(descriptor, uint32(len(f.Content)))
		out.Write(descriptor)

		central := []byte("PK\x01\x02")
		central = le.AppendUint16(central, version) // made by
		central = le.AppendUint16(central, version) // needed
		central = le.AppendUint16(central, flags)
		central = le.AppendUint16(central, deflate)
		central = le.AppendUint16(central, dosTime)
		central = le.AppendUint16(central, dosDate)
		central = le.AppendUint32(central, crc)
		central = le.AppendUint32(central, uint32(len(packed)))
		central = le.AppendUint32(central, uint32(len(f.Content)))
		central = le.AppendUint16(central, uint16(len(f.Name)))
		central = append(central, make([]byte, 12)...) // extra, comment, disk, attributes
		central = le.AppendUint32(central, uint32(offset))
		directory.Write(central)
		directory.WriteString(f.Name)
	}
	start := out.Len()
	out.Write(directory.Bytes())
	end := []byte("PK\x05\x06")
	end = append(end, 0, 0, 0, 0) // disk numbers
	end = le.AppendUint16(end, uint16(len(files)))
	end = le.AppendUint16(end, uint16(len(files)))
	end = le.AppendUint32(end, uint32(directory.Len()))
	end = le.AppendUint32(end, uint32(start))
	end = le.AppendUint16(end, 0) // no comment
	out.Write(end)
	return out.Bytes()
}

// --- the proof: the fixtures against the Java recordings ---

// fxIndexFile is golden-masters/index.json as the fixture tests read it.
type fxIndexFile struct {
	States []fxIndexState `json:"states"`
}

type fxIndexState struct {
	Name       string            `json:"name"`
	Slug       string            `json:"slug"`
	Params     map[string]string `json:"params"`
	Operations []fxIndexOp       `json:"operations"`
}

type fxIndexOp struct {
	OperationID     string            `json:"operationId"`
	Body            json.RawMessage   `json:"body"`
	BodyBase64      string            `json:"bodyBase64"`
	File            string            `json:"file"`
	ResponseHeaders map[string]string `json:"responseHeaders"`
}

const fxGoldenDir = "../../golden-masters"

func fxReadIndex(t *testing.T) fxIndexFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fxGoldenDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index fxIndexFile
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if len(index.States) == 0 {
		t.Fatal("golden-masters/index.json has no state")
	}
	return index
}

// fxAnswers reads every recorded JSON answer file: "state|operationId" to
// the decoded answer.
func fxAnswers(t *testing.T) map[string]any {
	t.Helper()
	answers := map[string]any{}
	for _, state := range fxReadIndex(t).States {
		for _, op := range state.Operations {
			if !strings.HasSuffix(op.File, ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(fxGoldenDir, op.File))
			if err != nil {
				t.Fatal(err)
			}
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatalf("%s: %v", op.File, err)
			}
			answers[state.Name+"|"+op.OperationID] = v
		}
	}
	return answers
}

// fxAt walks a decoded JSON value: a string is a key of an object, an int
// is an index of an array. A missing step fails the test.
func fxAt(t *testing.T, v any, path ...any) any {
	t.Helper()
	for _, step := range path {
		switch s := step.(type) {
		case string:
			object, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("no object at %v of %v", step, path)
			}
			v, ok = object[s]
			if !ok {
				t.Fatalf("no key %q (path %v)", s, path)
			}
		case int:
			list, ok := v.([]any)
			if !ok || s >= len(list) {
				t.Fatalf("no element %d (path %v)", s, path)
			}
			v = list[s]
		}
	}
	return v
}

// fxWant compares one recorded value with the value the fixtures give.
func fxWant(t *testing.T, what string, recorded, fixture any) {
	t.Helper()
	if n, ok := fixture.(int); ok {
		fixture = float64(n) // encoding/json decodes every number to float64
	}
	if !reflect.DeepEqual(recorded, fixture) {
		t.Errorf("%s: recorded %v, the fixtures give %v", what, recorded, fixture)
	}
}

func fxDigest(b []byte) string { return "sha256:" + fxSHA256(b) }

// fxTotal is the number of bytes of the files of a bundle.
func fxTotal(files map[string][]byte) int {
	total := 0
	for _, content := range files {
		total += len(content)
	}
	return total
}

func fxText(files map[string]string) map[string][]byte {
	b := map[string][]byte{}
	for name, text := range files {
		b[name] = []byte(text)
	}
	return b
}

func fxNames(files map[string][]byte) []any {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]any, len(names))
	for i, name := range names {
		out[i] = name
	}
	return out
}

// TestFixturesMatchJava holds every fixture to the bytes that the Java
// class makes. The lengths and digests were recorded on 2026-12-08 by a run
// of the compiled ProviderStates class of qits-artifacts-service (its
// static fields and static builders, read by reflection) on JDK 25.0.2 with
// commons-compress 1.28.0. The purge body is this service's own since it
// names a project (qits-5116).
func TestFixturesMatchJava(t *testing.T) {
	for _, fixture := range []struct {
		what   string
		bytes  []byte
		length int
		sha256 string
	}{
		{"the docs bundle", fxDocsBundle, 2071, "436e0cc48f7429d0315a29c03cb2d72c8ff1423053d2f0b8311fc633e0998dd4"},
		{"the changelog bundle", fxChangelogBundle, 2071, "f6b110ddfea40fed3eb9d056920460a61741b130f62f4f45a8ea46473ab6474a"},
		{"the first release bundle", fxReleaseDocsBundle, 2071, "f6b110ddfea40fed3eb9d056920460a61741b130f62f4f45a8ea46473ab6474a"},
		{"the second release bundle", fxNextReleaseDocsBundle, 2071, "48e647561664f0b191bd33e9dc948a7c4c088aabf4e9dc07f5307dc329d1b6a2"},
		{"the user-flows bundle", fxUserflowsBundle, 6167, "988912938fd5701cbbb82aba4516cd02a0bd3e2d0f6f71a635b5531a60f4b99c"},
		{"the older user-flows bundle", fxUserflowsOtherBundle, 2071, "4be9a02c01bba7b4ee63c77e8710eeea0a7ed184e6cf3250efc712e51be757ab"},
		{"the API-docs bundle", fxApidocsBundle, 2071, "73fce52d11c591c7d7e6d548656267ed68b6c65c0d612c14e0e2d5d342406512"},
		{"the routes bundle", fxRoutesBundle, 7703, "ffa18b9cc2e0e2cc229284f7c72fa268664e2ba13b80febb501ce3249493505b"},
		{"the routes bundle with viewports (PAX headers)", fxRoutesViewportsBundle, 17431, "9c0df6ee7536509bffedb28a2fce620a4bbf6a315b46bbd44e1a517e73e36ba3"},
		{"the qits-projects contracts bundle", fxContractsBundle, 7191, "4bd11786166d06015c6bb999f1b840d8dd7569670d93a37448e9d64a8f2b3f8a"},
		{"the qits-githost contracts bundle", fxGithostContractsBundle, 8727, "8ef6e514acfdd8fd199a8392cec5ff51a6742f9891d9042bfb6a2a34f758b4e1"},
		{"the first story", []byte(fxUserflowsFirstStoryMd), 128, "33ef5b564159de696d50e89e9813c32c793cdcb26e4a70b8250c4d420a3607ba"},
		{"the screenshot", fxUserflowsScreenshotBytes, 70, "497790947d4666760ce38f3c00e852c71fdb66cae849bae8e9ede352719e1581"},
		{"the OpenAPI document", []byte(fxApidocsOpenapiYml), 388, "ead27d831184491a6da78fbfbf4030ccc294503c94456ac8f77bb9346dfd6ed6"},
		{"the routes manifest", []byte(fxRoutesManifestJSON), 1886, "d2d7eb8e88efbce21767fa4d40679724d7de53212bcaaec39a4bc2b904e9c451"},
		{"the routes manifest with viewports", []byte(fxRoutesViewportsManifestJSON), 4099, "c848d8a67feb1d987aba97056c60db53ef513ebb5730f30214be31e9b327e10c"},
		{"the font", fxRoutesFontBytes, 10, "6b724e7b0530e208fd6ba12c9242a49bfbe6a93dc289a1f45ac4bd81621456ca"},
		{"the qits-projects entity map", []byte(fxContractsEntitiesJSON), 2754, "911effd3e103c734b9973aeccf2c658ffdbd0af17a9163835aff6e97cfe5344e"},
		{"the qits-projects index", []byte(fxProjectsGoldenIndexJSON), 632, "7f21a850ef3c52123e122c77997e8b253941987e0d5b3bc0e7869afa193f1a4e"},
		{"the qits-projects answer file", []byte(fxProjectsListProjectsJSON), 184, "83786531544ba8d4a1a3aa7ef38de089df248b230550fb83e9e51b968f6413ee"},
		{"the qits-githost contracts.json", []byte(fxGithostContractsJSON), 101, "79c0e480fa66610148bc283134de6c8cfdd106f3c5dcd0867376d3dcb7a9dec9"},
		{"the qits-githost entity map", []byte(fxGithostEntitiesJSON), 1085, "0858a8db63e31b78488252b80d73685ae9d255f405ef941cd2a392569e80f25c"},
		{"the qits-githost index", []byte(fxGithostGoldenIndexJSON), 1553, "4c9ba61be59deeb50ddda5dc41375c4d13699fdf81cb75d7f52e746df415732d"},
		{"the qits-githost first answer file", []byte(fxGithostListGitProjectsJSON), 85, "adfaebe8d786ae302e09d577c297bdd284ec3a8f7a17d5318a7cd60c8dc3dccb"},
		{"the qits-githost second answer file", []byte(fxGithostGetGitRepositoryJSON), 85, "c4d7a62d1217040e28c1b5272609240723e09ad85f775acb91a59467bfe569cd"},
		{"the SBOM document", []byte(fxSbomDocument), 921, "d041a852de37bb7da84b49234b59978aa9984d0706987af57d92b5577ff2d386"},
		{"the Maven page SBOM document", []byte(fxMavenPageSbomDocument), 909, "0ae7ddf8aa022aac25243775b3812921e67ffb7541eeebf2c27941172e5fce5d"},
		{"the npm page SBOM document", []byte(fxNpmPageSbomDocument), 905, "784116a03937521cbcd4121ea2c71e549f4a7fe070fc70aef0cfc6cc1d42dbea"},
		{"the Go SBOM document", []byte(fxGoSbomDocument), 1264, "a27ede24a052b90cb770d6176c86d70ee239f0d85ff9d7050f44faab733c361d"},
		{"the recorded daemon publish", []byte(fxDaemonBytes), 25, "4f9031abb206086348b2dcfb530f470d2aeaac2396d23dd88292cd6befaab8b2"},
		{"the recorded jar", []byte(fxMavenJarBytes), 22, "32d667a52cd1dcde47cb4ebd51c5e65ba8195f8960a2ad6d0af33e81a15c14b2"},
		{"the upload PNG", fxBaselineUploadPng, 33, "4887258618fcf9681113327885cc6f141a6197b4581f096d3a60afd0d4b32eff"},
		{"the held PNG", fxBaselineHeldPng, 33, "330cd821b065be158d5316ca02decbaed6f5534c0d0ab3cbcc75967834a2849f"},
		{"the GC pins", []byte(fxGcPins), 845, "8baa6c85ec9f51391ed79b83d47317b87fe0143ce9990b03cad56922cf63e110"},
		{"the GC pins that cannot be filed", []byte(fxGcPinsUnfileable), 845, "74ab10e3fca91ee8a6d263fb66f45e8549badd706a5deb302e73902b0103bccd"},
		{"the purge body", []byte(fxPurgeBody), 66, "5ab2f51be8a37239244e5206c730261044e1be8d84469c0ca28a8fe6961692d9"},
		{"the pom of contract-maven 2100.1.0", []byte(fxMavenPom(stMavenArtifact, stMavenVersion)), 206, "38268a2cacaace03177b71483f839cf442df30399b2484306da875d99a30090b"},
		{"the pom of contract-maven 2100.2.0", []byte(fxMavenPom(stMavenArtifact, stMavenPageNewerVersion)), 206, "4301dab2fb814440f139898d3b82d0fb37816087b73075ef88d5191f81b8c208"},
		{"the pom of contract-absent", []byte(fxMavenPom(stMavenAbsentArtifact, stMavenVersion)), 207, "3c3c289bf0382f81446303feeb0461849fb1d22bcf11a1c594366cca71b0fe16"},
		{"the golden-masters pom of the purge state", []byte(fxMavenPom(stPurgeArtifact, stMavenVersion)), 227, "5acb49f0813b6bcab5502601832456b5697a8a25d1c33136b570ab23e6f2aa85"},
		{"the npm tarball of contract-package", fxNpmTarball(stNpmPackage, stNpmVersion), 2071, "d1ce2a33059520a9d1a2708c8f9aa698ec07bc6da961e82b311700fdc504a20e"},
		{"the npm tarball of contract-absent-package", fxNpmTarball(stNpmAbsentPackage, stNpmVersion), 2071, "93c6ea4ff7da7164fe952d645171aa84f764baec605884f0f1ff10911e13960f"},
		{"the npm tarball of the scoped package 2100.1.0", fxNpmTarball(stNpmScopedPackage, stNpmPageOlderVersion), 2071, "dac85a2e26c589e0eeaba294bf591fe16d4d9015617134b5f711f3157be30bc8"},
		{"the npm tarball of the scoped package 2100.2.0", fxNpmTarball(stNpmScopedPackage, stNpmPageNewerVersion), 2071, "472a1440a088334b29efb1c4a7cc229b67d18ea7333073835803821b800e57f9"},
		{"the npm publish document of contract-package", []byte(fxNpmPublishDocument(stNpmPackage, stNpmVersion)), 3314, "f04c651c6358c0e1260b6bb097061db6af20b2713f7571086ecf84eaacc610ea"},
		{"the npm publish document of contract-absent-package", []byte(fxNpmPublishDocument(stNpmAbsentPackage, stNpmVersion)), 3349, "b86b66bf9ee00c6968ab17c8d143edcbdf09f6f2d1505b3e191b51725f3a5ab2"},
		{"the npm publish document of the scoped package 2100.1.0", []byte(fxNpmPublishDocument(stNpmScopedPackage, stNpmPageOlderVersion)), 3359, "9a15ca559284c6bfa88e731147a769e251150dc5c6af899065a44ef07184869e"},
		{"the npm publish document of the scoped package 2100.2.0", []byte(fxNpmPublishDocument(stNpmScopedPackage, stNpmPageNewerVersion)), 3359, "0a7d0612a30005c36bafac7085b0aa48a3bd169cc09e431f80720c9c08e1728d"},
		{"the go.mod of contract-module", []byte(fxGoMod(stGoModule)), 47, "2ffd1f067187ea3f0bd6c1a0a08022d42b6a83e87c282330d69c6e71db1d7686"},
		{"the go.mod of contract-absent-module", []byte(fxGoMod(stGoAbsentModule)), 54, "1c8eac305f8b34b24f886905f30c24f732766055db2c20dc326ffd07eabf90da"},
		{"the go.mod of contract-zipless-module", []byte(fxGoMod(stGoZiplessModule)), 55, "928bc64c6b2cd11b1c75faa3e9f706ac7a8b9c1d54c92bdc94f8edbe0a2f337b"},
		{"the zip of contract-module", fxGoModuleZip(stGoModule), 501, "226afdea46d9ca67f33c1a2dad61cb27dba83d84fdfa59e5a972e670d7230a34"},
		{"the zip of contract-absent-module", fxGoModuleZip(stGoAbsentModule), 536, "55be4fc1424004a69f0b25c58c20d2d8a91aa9bc90e7f45f522a12577f375541"},
		{"the zip of contract-zipless-module", fxGoModuleZip(stGoZiplessModule), 541, "a756015d06da5ae8ac092aba930324b9f789cf744ecbbefb9947202b1c1e06ca"},
		{"the layer of the image", fxBuildImage(fxImageContent).Layer, 2071, "04b1f7c241da5d00ad083d3a67a57924449ec7e2cfa0c5f6ff6411fe2d5439f1"},
		{"the layer of the superseded image", fxBuildImage(fxSupersededImageContent).Layer, 2071, "f2ebceb4d0897d485e32dcc8b6af5c05cea46740d878f1812f3176f22dae9825"},
	} {
		if len(fixture.bytes) != fixture.length {
			t.Errorf("%s: %d bytes, Java makes %d", fixture.what, len(fixture.bytes), fixture.length)
		}
		if got := fxSHA256(fixture.bytes); got != fixture.sha256 {
			t.Errorf("%s: sha256 %s, Java makes %s", fixture.what, got, fixture.sha256)
		}
	}
}

// TestFixturesRecordedRequestBodies holds the fixtures to every request
// body that golden-masters/index.json records. A bodyBase64 and a text body
// must be the same bytes. The index keeps a JSON body as a JSON value, not
// as text, so there the fixture must decode to the same value.
func TestFixturesRecordedRequestBodies(t *testing.T) {
	bodies := map[string][]byte{
		"a ci-baselines repository without the blob|uploadBlob":                                         fxBaselineUploadPng,
		"a daemon nothing has published|putDaemon":                                                      []byte(fxDaemonBytes),
		"a daemon with two versions|putDaemon":                                                          []byte(fxDaemonBytes),
		"a go module version with its go.mod published and no zip yet|putGoModuleZip":                   fxGoModuleZip(stGoZiplessModule),
		"a published docs site|putDocs":                                                                 fxDocsBundle,
		"no docs bundle published for the coordinate|putDocs":                                           fxDocsBundle,
		"ci-baselines holds the listed blobs|putDocs":                                                   []byte(fxBaselineList),
		"ci-baselines lacks a listed blob|putDocs":                                                      []byte(fxBaselineList),
		"no go module with the given path|putGoModuleMod":                                               []byte(fxGoMod(stGoAbsentModule)),
		"no maven artifact published at the version|putMavenFile":                                       []byte(fxMavenPom(stMavenAbsentArtifact, stMavenVersion)),
		"no maven jar published at the version|putMavenFile":                                            []byte(fxMavenJarBytes),
		"an npm package published at a version|putNpmDistTag":                                           []byte("\"" + stNpmVersion + "\""),
		"no npm package with the given name|putNpmPackage":                                              []byte(fxNpmPublishDocument(stNpmAbsentPackage, stNpmVersion)),
		"an sbom published for the coordinate|putSbom":                                                  []byte(fxSbomDocument),
		"no sbom published for the coordinate|putSbom":                                                  []byte(fxSbomDocument),
		"a registry handed a pin it cannot file|sweepGc":                                                []byte(fxGcPinsUnfileable),
		"a registry with unpinned identities|planGcWithSuppliedPins":                                    []byte(fxGcPins),
		"a registry with unpinned identities|sweepGc":                                                   []byte(fxGcPins),
		"a registry with a test baseline that a release names|planGcWithSuppliedPins":                   []byte(fxGcPinsWithBaselines),
		"a registry with a test baseline that a release names|sweepGc":                                  []byte(fxGcPinsWithBaselines),
		"a registry handed the images of the nodes instead of the runner images|planGcWithSuppliedPins": []byte(fxGcPinsOfNodes),
		"a registry handed the images of the nodes instead of the runner images|sweepGc":                []byte(fxGcPinsOfNodes),
		"a repository with unpinned identities|planGcRepositoriesWithSuppliedPins":                      []byte(fxGcPins),
		"a mirror holding a pinned and an unpinned tag|sweepMirrorGc":                                   []byte(`{"pins":{"images":[{"name":"hub/library/postgres","version":"18.4"},{"name":"node","version":"24-alpine"},{"name":"quay/quarkus/ubi9-quarkus-mandrel-builder-image","version":"jdk-25"}]},"dryRun":true}`),
		"an application with published artifacts|purgeApplication":                                      []byte(fxPurgeBody),
	}
	seen := 0
	for _, state := range fxReadIndex(t).States {
		for _, op := range state.Operations {
			if op.Body == nil && op.BodyBase64 == "" {
				continue
			}
			key := state.Name + "|" + op.OperationID
			fixture, known := bodies[key]
			if !known {
				t.Errorf("%s: the index records a body and no fixture is held to it", key)
				continue
			}
			seen++
			switch {
			case op.BodyBase64 != "":
				recorded, err := base64.StdEncoding.DecodeString(op.BodyBase64)
				if err != nil {
					t.Fatalf("%s: %v", key, err)
				}
				if !bytes.Equal(recorded, fixture) {
					t.Errorf("%s: the fixture (%d bytes, %s) is not the recorded bodyBase64 (%d bytes, %s)",
						key, len(fixture), fxSHA256(fixture), len(recorded), fxSHA256(recorded))
				}
			case op.Body[0] == '"':
				var text string
				if err := json.Unmarshal(op.Body, &text); err != nil {
					t.Fatalf("%s: %v", key, err)
				}
				if text != string(fixture) {
					t.Errorf("%s: the fixture %q is not the recorded text body %q", key, fixture, text)
				}
			default:
				var recorded, built any
				if err := json.Unmarshal(op.Body, &recorded); err != nil {
					t.Fatalf("%s: %v", key, err)
				}
				if err := json.Unmarshal(fixture, &built); err != nil {
					t.Fatalf("%s: the fixture is not JSON: %v", key, err)
				}
				if !reflect.DeepEqual(recorded, built) {
					t.Errorf("%s: the fixture does not decode to the recorded JSON body", key)
				}
			}
		}
	}
	if seen != len(bodies) {
		t.Errorf("%d bodies are held to the index, the table names %d", seen, len(bodies))
	}
}

// TestFixturesArchivesRead reads the fixtures back with the standard
// library: every bundle is a gzip of a tar that holds its files, long names
// too, and every Go module zip holds its two files.
func TestFixturesArchivesRead(t *testing.T) {
	for what, bundle := range map[string]struct {
		packed []byte
		files  map[string][]byte
	}{
		"docs":          {fxDocsBundle, fxText(map[string]string{stDocsPath: fxDocsIndexHTML})},
		"userflows":     {fxUserflowsBundle, fxUserflowsFiles},
		"routes":        {fxRoutesBundle, fxRoutesFiles},
		"viewports":     {fxRoutesViewportsBundle, fxRoutesViewportsFiles},
		"contracts":     {fxContractsBundle, fxText(fxContractsFiles)},
		"githost":       {fxGithostContractsBundle, fxText(fxGithostContractsFiles)},
		"excluded":      {fxExcludedContractsBundle, fxText(fxExcludedContractsFiles)},
		"consumer-only": {fxConsumerOnlyContractsBundle, fxText(fxConsumerOnlyContractsFiles)},
	} {
		unzipped, err := gzip.NewReader(bytes.NewReader(bundle.packed))
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		reader := tar.NewReader(unzipped)
		got := map[string][]byte{}
		for {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			content, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("%s: %s: %v", what, header.Name, err)
			}
			if header.Mode != 0o644 || header.Uid != 0 || header.Gid != 0 || header.ModTime.Unix() != 0 {
				t.Errorf("%s: %s: mode %o uid %d gid %d mtime %v", what, header.Name, header.Mode, header.Uid, header.Gid, header.ModTime)
			}
			got[header.Name] = content
		}
		if !reflect.DeepEqual(got, bundle.files) {
			t.Errorf("%s: the tar does not hold the files of the bundle (it holds %v)", what, fxNames(got))
		}
	}

	for content, stream := range fxDeflated {
		packed, _ := hex.DecodeString(stream)
		inflated, err := io.ReadAll(flate.NewReader(bytes.NewReader(packed)))
		if err != nil || string(inflated) != content {
			t.Errorf("the recorded deflate stream of %q inflates to %q (%v)", content, inflated, err)
		}
	}
	for _, module := range []string{stGoModule, stGoAbsentModule, stGoZiplessModule} {
		packed := fxGoModuleZip(module)
		reader, err := zip.NewReader(bytes.NewReader(packed), int64(len(packed)))
		if err != nil {
			t.Fatalf("%s: %v", module, err)
		}
		prefix := module + "@" + stGoVersion + "/"
		want := []fxZipFile{{prefix + "go.mod", fxGoMod(module)}, {prefix + "contract.go", "package contract\n"}}
		if len(reader.File) != len(want) {
			t.Fatalf("%s: %d files in the zip", module, len(reader.File))
		}
		for i, file := range reader.File {
			opened, err := file.Open()
			if err != nil {
				t.Fatalf("%s: %v", file.Name, err)
			}
			content, err := io.ReadAll(opened) // the reader checks the CRC-32
			opened.Close()
			if err != nil || file.Name != want[i].Name || string(content) != want[i].Content {
				t.Errorf("%s: file %d is %s with %q (%v)", module, i, file.Name, content, err)
			}
		}
	}
}

// fxServed names the fixture that the service serves for a recorded
// operation: "state|operationId" to the bytes. A getDocsFile is not here:
// its fixture is the file of the state's bundle that the "path" param names
// (fxDocsOf).
func fxServed() map[string][]byte {
	manifest := fxBuildImage(fxImageContent).Manifest
	return map[string][]byte{
		"a ci-baselines repository holding a blob|getBlob":                 fxBaselineHeldPng,
		"a ci-baselines repository holding a blob|headBlob":                fxBaselineHeldPng,
		"a daemon with two versions|getDaemon":                             fxDaemonContent(stDaemonVersion),
		"a daemon with two versions|headDaemon":                            fxDaemonContent(stDaemonVersion),
		"an apk with two versions|getApkLatest":                            fxApkContent(stApkVersion),
		"an apk with two versions|headApkLatest":                           fxApkContent(stApkVersion),
		"the qits CLI published as a daemon|getDaemon":                     fxCliDaemonContent(),
		"the qits CLI published as a daemon|headDaemon":                    fxCliDaemonContent(),
		"an sbom published for the coordinate|getSbom":                     []byte(fxSbomDocument),
		"an sbom published for the coordinate|headSbom":                    []byte(fxSbomDocument),
		"a go module with an sbom|getSbom":                                 []byte(fxGoSbomDocument),
		"a maven coordinate with an sbom on one of two versions|getSbom":   []byte(fxMavenPageSbomDocument),
		"a scoped npm package with an sbom on one of two versions|getSbom": []byte(fxNpmPageSbomDocument),
		"a maven artifact published at a version|getMavenFile":             []byte(fxMavenPom(stMavenArtifact, stMavenVersion)),
		"a maven jar published at a version|getMavenFile":                  []byte(fxMavenJarBytes),
		"an image pushed under a tag|getImageManifest":                     manifest,
		"an image pushed under a tag|headImageManifest":                    manifest,
		"an npm package published at a version|headNpmTarball":             fxNpmTarball(stNpmPackage, stNpmVersion),
	}
}

// fxDocsOf names the docs versions that a state publishes of the site its
// recorded answers are about: version to the files of the bundle.
func fxDocsOf(state string) map[string]map[string][]byte {
	index := fxText(map[string]string{stDocsPath: fxDocsIndexHTML})
	changelog := fxText(map[string]string{stChangelogFile: fxChangelogMd})
	routes := map[string]map[string][]byte{stRoutesVersion: fxRoutesFiles}
	projects := map[string]map[string][]byte{stDocsVersion: fxText(fxContractsFiles)}
	githost := map[string]map[string][]byte{stDocsVersion: fxText(fxGithostContractsFiles)}
	excluded := map[string]map[string][]byte{stDocsVersion: fxText(fxExcludedContractsFiles)}
	consumerOnly := map[string]map[string][]byte{stDocsVersion: fxText(fxConsumerOnlyContractsFiles)}
	userflows := map[string]map[string][]byte{
		stUserflowsVersion:      fxUserflowsFiles,
		stUserflowsOtherVersion: fxText(map[string]string{stUserflowsReadme: fxUserflowsOtherReadmeMd}),
	}
	return map[string]map[string]map[string][]byte{
		"a published docs site":                                          {stDocsVersion: index},
		"a docs site published from two branches":                        {stDocsVersion: index, stDocsFeatureVersion: index},
		"a docs site published with a content hash":                      {stDocsVersion: index},
		"a store holding one artifact of every kind":                     {stDocsVersion: index},
		"a docs site published by two releases":                          {stDocsVersion: changelog, stDocsFeatureVersion: fxText(map[string]string{stChangelogFile: fxNextChangelogMd})},
		"a repository with published changelogs":                         {stChangelogVersion: changelog},
		"a published markdown docs bundle":                               userflows,
		"a published markdown docs bundle image":                         userflows,
		"a published apidocs bundle":                                     {stApidocsVersion: fxText(map[string]string{stApidocsPath: fxApidocsOpenapiYml})},
		"a published routes bundle":                                      routes,
		"a published routes bundle freeze":                               routes,
		"a published routes bundle font":                                 routes,
		"a published routes bundle with kinds and viewports":             {stRoutesViewportsVersion: fxRoutesViewportsFiles},
		"a published contracts bundle with an entity map":                projects,
		"a published contracts bundle a dependency points into":          projects,
		"a published contracts bundle with a golden-master index":        githost,
		"a published contracts bundle with a projection entity":          githost,
		"a contracts site with excluded calls":                           excluded,
		"a contracts site with an excluded-calls report":                 excluded,
		"a contracts site with excluded calls and a golden-master index": excluded,
		"a consumer-only contracts site":                                 consumerOnly,
		"a consumer-only contracts site with an excluded-calls report":   consumerOnly,
		"a consumer-only contracts site without golden masters":          consumerOnly,
	}[state]
}

// fxDocsFile is the file that the getDocsFile of a state reads: the file of
// its newest bundle that the "path" param names (CHANGELOG.md in the
// changelog state, whose path is fixed).
func fxDocsFile(t *testing.T, state fxIndexState) []byte {
	t.Helper()
	version, path := state.Params["version"], state.Params["path"]
	if path == "" {
		path = stChangelogFile
	}
	content, held := fxDocsOf(state.Name)[version][path]
	if !held {
		t.Fatalf("%s: no bundle of the state holds %s at %s", state.Name, path, version)
	}
	return content
}

// TestFixturesResponseHeaders holds the fixtures to the recorded response
// headers that come from bytes: Content-Length, ETag (the sha256 in quotes)
// and Docker-Content-Digest. Every operation that records one of them must
// name its fixture.
func TestFixturesResponseHeaders(t *testing.T) {
	served := fxServed()
	checked := 0
	for _, state := range fxReadIndex(t).States {
		for _, op := range state.Operations {
			length, hasLength := op.ResponseHeaders["Content-Length"]
			etag, hasETag := op.ResponseHeaders["ETag"]
			digest, hasDigest := op.ResponseHeaders["Docker-Content-Digest"]
			if !hasLength && !hasETag && !hasDigest {
				continue
			}
			key := state.Name + "|" + op.OperationID
			fixture, known := served[key]
			switch op.OperationID {
			case "getDocsFile", "getDocsPageFile", "getDocsPageIndex":
				fixture, known = fxDocsFile(t, state), true
			}
			if !known {
				t.Errorf("%s: the index records %v and no fixture is held to it", key, op.ResponseHeaders)
				continue
			}
			checked++
			if hasLength && length != strconv.Itoa(len(fixture)) {
				t.Errorf("%s: Content-Length %s, the fixture has %d bytes", key, length, len(fixture))
			}
			if hasETag && etag != "\""+fxSHA256(fixture)+"\"" {
				t.Errorf("%s: ETag %s, the fixture has sha256 %s", key, etag, fxSHA256(fixture))
			}
			if hasDigest && digest != fxDigest(fixture) {
				t.Errorf("%s: Docker-Content-Digest %s, the fixture has %s", key, digest, fxDigest(fixture))
			}
		}
	}
	if checked != 38 {
		t.Errorf("%d operations with byte headers were checked, the index has 38", checked)
	}
}

// TestFixturesAnswerFiles holds the fixtures to the recorded answers of
// getDocsFile. An answer file that is not JSON must be the file of the
// bundle, byte for byte. The recorder writes a JSON answer again with an
// indent of two, so there the file of the bundle must decode to the same
// value (its bytes are held by the ETag in TestFixturesResponseHeaders).
func TestFixturesAnswerFiles(t *testing.T) {
	checked := 0
	for _, state := range fxReadIndex(t).States {
		for _, op := range state.Operations {
			if op.OperationID != "getDocsFile" || op.File == "" {
				continue
			}
			recorded, err := os.ReadFile(filepath.Join(fxGoldenDir, op.File))
			if err != nil {
				t.Fatal(err)
			}
			fixture := fxDocsFile(t, state)
			if strings.HasSuffix(op.File, ".json") {
				var want, got any
				if err := json.Unmarshal(recorded, &want); err != nil {
					t.Fatalf("%s: %v", op.File, err)
				}
				if err := json.Unmarshal(fixture, &got); err != nil {
					t.Fatalf("%s: the file of the bundle is not JSON: %v", op.File, err)
				}
				if !reflect.DeepEqual(want, got) {
					t.Errorf("%s: the file of the bundle does not decode to the answer file", op.File)
				}
			} else if !bytes.Equal(recorded, fixture) {
				t.Errorf("%s: the answer file is not the file of the bundle (%d and %d bytes)", op.File, len(recorded), len(fixture))
			}
			checked++
		}
	}
	if checked != 15 {
		t.Errorf("%d docs answer files were checked, the index has 15 (11 .json, 2 .md, .yml, .html)", checked)
	}
}

// TestFixturesAnswerValues holds the fixtures to the values inside the
// recorded JSON answers that come from bytes: sizes, digests, file counts
// and file lists.
func TestFixturesAnswerValues(t *testing.T) {
	answers := fxAnswers(t)
	answer := func(key string) any {
		t.Helper()
		v, recorded := answers[key]
		if !recorded {
			t.Fatalf("no recorded answer %s", key)
		}
		return v
	}

	// Docs: every version entry of every docs answer of the states in fxDocsOf.
	docsVersions := 0
	for _, state := range fxReadIndex(t).States {
		published := fxDocsOf(state.Name)
		if published == nil {
			continue
		}
		entry := func(key string, v any) {
			t.Helper()
			object := v.(map[string]any)
			files, known := published[object["version"].(string)]
			if !known {
				t.Errorf("%s: version %v is not in fxDocsOf", key, object["version"])
				return
			}
			docsVersions++
			fxWant(t, key+" fileCount", object["fileCount"], len(files))
			size, total := object["sizeBytes"], "sizeBytes"
			if _, has := object["totalBytes"]; has {
				size, total = object["totalBytes"], "totalBytes"
			}
			fxWant(t, key+" "+total, size, fxTotal(files))
			if list, has := object["files"]; has {
				fxWant(t, key+" files", list, fxNames(files))
			}
		}
		for _, op := range state.Operations {
			key := state.Name + "|" + op.OperationID
			switch op.OperationID {
			case "getDocsVersion":
				entry(key, answer(key))
			case "listDocsVersions", "listDocsVersionSummaries":
				versions := fxAt(t, answer(key), "versions").([]any)
				// The two-branches listing is filtered to one branch by its query.
				if state.Name != "a docs site published from two branches" {
					fxWant(t, key+" number of versions", float64(len(versions)), len(published))
				}
				for _, v := range versions {
					entry(key, v)
				}
			}
		}
	}
	if docsVersions != 23 {
		t.Errorf("%d docs version entries were checked, the answers have 23", docsVersions)
	}
	fxWant(t, "listDocsSiteSummaries sizeBytes",
		fxAt(t, answer("a store holding one artifact of every kind|listDocsSiteSummaries"), "sites", 0, "sizeBytes"), len(fxDocsIndexHTML))

	// Daemons: newest first.
	newer, older := fxDaemonContent(stDaemonVersion), fxDaemonContent(stDaemonOlderVersion)
	versions := answer("a daemon with two versions|listDaemonVersions")
	for i, binary := range [][]byte{newer, older} {
		fxWant(t, "listDaemonVersions digest", fxAt(t, versions, "versions", i, "digest"), fxDigest(binary))
		fxWant(t, "listDaemonVersions sizeBytes", fxAt(t, versions, "versions", i, "sizeBytes"), len(binary))
	}
	fxWant(t, "listDaemons sizeBytes of two versions",
		fxAt(t, answer("a daemon with two versions|listDaemons"), "daemons", 0, "sizeBytes"), len(newer)+len(older))
	fxWant(t, "listDaemons sizeBytes of the CLI",
		fxAt(t, answer("the qits CLI published as a daemon|listDaemons"), "daemons", 0, "sizeBytes"), len(fxCliDaemonContent()))
	fxWant(t, "listDaemons sizeBytes of one version",
		fxAt(t, answer("a store holding one artifact of every kind|listDaemons"), "daemons", 0, "sizeBytes"), len(newer))

	// npm: the packument repeats the dist of the publish document.
	var document any
	if err := json.Unmarshal([]byte(fxNpmPublishDocument(stNpmPackage, stNpmVersion)), &document); err != nil {
		t.Fatal(err)
	}
	packument := answer("an npm package published at a version|getNpmPackument")
	for _, field := range []string{"shasum", "integrity"} {
		fxWant(t, "getNpmPackument dist."+field,
			fxAt(t, packument, "versions", stNpmVersion, "dist", field), fxAt(t, document, "versions", stNpmVersion, "dist", field))
	}
	scoped := answer("a scoped npm package with an sbom on one of two versions|listNpmVersionSummaries")
	for i, version := range []string{stNpmPageOlderVersion, stNpmPageNewerVersion} {
		fxWant(t, "listNpmVersionSummaries tarballSizeBytes "+version,
			fxAt(t, scoped, "versions", i, "tarballSizeBytes"), len(fxNpmTarball(stNpmScopedPackage, version)))
	}
	fxWant(t, "listNpmVersionSummaries tarballSizeBytes of contract-package",
		fxAt(t, answer("a store holding one artifact of every kind|listNpmVersionSummaries"), "versions", 0, "tarballSizeBytes"),
		len(fxNpmTarball(stNpmPackage, stNpmVersion)))

	// Maven: a version with a jar and a pom, and a version with a pom only.
	paged := answer("a maven coordinate with an sbom on one of two versions|listMavenVersionSummaries")
	whole := 0
	for i, version := range []string{stMavenPageOlderVersion, stMavenPageNewerVersion} {
		size := len(fxMavenJar(version)) + len(fxMavenPom(stMavenArtifact, version))
		whole += size
		fxWant(t, "listMavenVersionSummaries sizeBytes "+version, fxAt(t, paged, "versions", i, "sizeBytes"), size)
	}
	fxWant(t, "listMavenPackages sizeBytes of two versions",
		fxAt(t, answer("a maven coordinate with an sbom on one of two versions|listMavenPackages"), "packages", 0, "sizeBytes"), whole)
	pom := len(fxMavenPom(stMavenArtifact, stMavenVersion))
	fxWant(t, "listMavenVersionSummaries sizeBytes of a pom",
		fxAt(t, answer("a store holding one artifact of every kind|listMavenVersionSummaries"), "versions", 0, "sizeBytes"), pom)
	fxWant(t, "listMavenPackages sizeBytes of a pom",
		fxAt(t, answer("a store holding one artifact of every kind|listMavenPackages"), "packages", 0, "sizeBytes"), pom)

	// Images: the size of a manifest is the manifest, its config and its layer.
	image, superseded := fxBuildImage(fxImageContent), fxBuildImage(fxSupersededImageContent)
	size := func(i fxImage) int { return len(i.Manifest) + len(i.Config) + len(i.Layer) }
	for _, state := range []string{"a store holding one artifact of every kind", "an image with a manifest no tag names"} {
		manifests := answer(state + "|listImageManifestSummaries")
		fxWant(t, state+" manifest digest", fxAt(t, manifests, "manifests", 0, "digest"), fxDigest(image.Manifest))
		fxWant(t, state+" manifest sizeBytes", fxAt(t, manifests, "manifests", 0, "sizeBytes"), size(image))
		tags := answer(state + "|listImageTagSummaries")
		fxWant(t, state+" tag digest", fxAt(t, tags, "tags", 0, "digest"), fxDigest(image.Manifest))
		fxWant(t, state+" tag sizeBytes", fxAt(t, tags, "tags", 0, "sizeBytes"), size(image))
	}
	untagged := answer("an image with a manifest no tag names|listImageManifestSummaries")
	fxWant(t, "the untagged manifest digest", fxAt(t, untagged, "manifests", 1, "digest"), fxDigest(superseded.Manifest))
	fxWant(t, "the untagged manifest sizeBytes", fxAt(t, untagged, "manifests", 1, "sizeBytes"), size(superseded))
	fxWant(t, "listImages sizeBytes of two manifests",
		fxAt(t, answer("an image with a manifest no tag names|listImages"), "images", 0, "sizeBytes"), size(image)+size(superseded))
	fxWant(t, "listImages sizeBytes of one manifest",
		fxAt(t, answer("a store holding one artifact of every kind|listImages"), "images", 0, "sizeBytes"), size(image))

	// SBOMs.
	for state, document := range map[string]string{
		"a go module with an sbom":                                 fxGoSbomDocument,
		"a maven coordinate with an sbom on one of two versions":   fxMavenPageSbomDocument,
		"a scoped npm package with an sbom on one of two versions": fxNpmPageSbomDocument,
	} {
		listing := answer(state + "|listSbomVersions")
		fxWant(t, state+" sbom digest", fxAt(t, listing, "versions", 0, "digest"), fxDigest([]byte(document)))
		fxWant(t, state+" sbom sizeBytes", fxAt(t, listing, "versions", 0, "sizeBytes"), len(document))
	}

	// The upload answers with the blob id, and the content-hash reads with the hash.
	fxWant(t, "uploadBlob id",
		fxAt(t, answer("a ci-baselines repository without the blob|uploadBlob"), "id"), fxSHA256(fxBaselineUploadPng))
	for _, state := range []string{"a content hash recorded for the coordinate", "a content hash recorded for an npm package"} {
		for _, op := range []string{"getContentHash", "getNewestContentHash"} {
			fxWant(t, state+" "+op, fxAt(t, answer(state+"|"+op), "contentHash"), stContentHash)
		}
	}
}

// TestFixturesStatesAndParams: every state of golden-masters/index.json has
// a set-up, there is no set-up of another name, and the params of every
// set-up are the recorded params. The params that are digests (the blob ids)
// are computed from the fixtures, so they are held to the index here too.
func TestFixturesStatesAndParams(t *testing.T) {
	index := fxReadIndex(t)
	recorded := map[string]bool{}
	for _, state := range index.States {
		recorded[state.Name] = true
		params, known := stParams[state.Name]
		if !known {
			t.Errorf("%s: no set-up", state.Name)
			continue
		}
		want := state.Params
		if want == nil {
			want = map[string]string{}
		}
		if got := params(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the set-up returns %v, the index records %v", state.Name, got, want)
		}
	}
	// The Java service's 54, the two inventory states, the apk state and the
	// eight mirror states and the six excluded-calls contracts states of
	// this service, and the runner image state of qits-4786
	// and the baseline state of qits-5380, and the two list states of qits-5507,
	// and the state of qits-5958 with the images of the nodes.
	if len(index.States) != 76 {
		t.Errorf("the index has %d states, want 76", len(index.States))
	}
	registered := map[string]bool{}
	for _, name := range states.Names() {
		registered[name] = true
		if !recorded[name] {
			t.Errorf("%s: a set-up of a state the index does not record", name)
		}
	}
	for name := range recorded {
		if !registered[name] {
			t.Errorf("%s: not in states.Names()", name)
		}
	}
	for name := range stParams {
		if !recorded[name] {
			t.Errorf("%s: params of a state the index does not record", name)
		}
	}
	for _, id := range []struct {
		state string
		png   []byte
	}{
		{"a ci-baselines repository without the blob", fxBaselineUploadPng},
		{"a ci-baselines repository holding a blob", fxBaselineHeldPng},
	} {
		for _, state := range index.States {
			if state.Name == id.state && state.Params["id"] != fxSHA256(id.png) {
				t.Errorf("%s: the recorded id %s is not the sha256 of the PNG", id.state, state.Params["id"])
			}
		}
	}
}
