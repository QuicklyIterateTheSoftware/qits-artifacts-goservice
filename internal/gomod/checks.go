package gomod

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
)

// The caps of the two small files. The zip's cap is Config.Limits.GoZip.
const (
	MaxModBytes  = 16 << 20
	MaxInfoBytes = 64 << 10
)

// refusal is a check that failed: the status and the plain-text body.
type refusal struct {
	status  int
	message string
}

func (r *refusal) Error() string { return r.message }

func refuse(status int, format string, args ...any) *refusal {
	return &refusal{status, fmt.Sprintf(format, args...)}
}

// moduleDirective returns the path the module directive of a go.mod names.
// found is false when there is none. It reads "module path", `module "path"`
// and the block form, and drops comments. Nothing else in the file is read.
func moduleDirective(goMod []byte) (path string, found bool) {
	inBlock := false
	for _, line := range strings.Split(string(goMod), "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if inBlock {
			if line == ")" {
				inBlock = false
				continue
			}
			return unquote(line), true
		}
		if line == "module (" {
			inBlock = true
			continue
		}
		if strings.HasPrefix(line, "module ") || strings.HasPrefix(line, "module\t") {
			return unquote(strings.TrimSpace(line[len("module"):])), true
		}
	}
	return "", false
}

func unquote(token string) string {
	if len(token) >= 2 && (token[0] == '"' && token[len(token)-1] == '"' || token[0] == '`' && token[len(token)-1] == '`') {
		return token[1 : len(token)-1]
	}
	return token
}

// checkMod: the .mod names its own module.
func checkMod(module string, f *os.File) error {
	raw, err := io.ReadAll(io.LimitReader(f, MaxModBytes+1))
	if err != nil {
		return refuse(500, "could not read a stored file back: %s", err)
	}
	declared, found := moduleDirective(raw)
	if !found {
		declared = "null" // the Java service prints its null here
	}
	if !found || declared != module {
		return refuse(400, "the .mod declares module %s, not %s", declared, module)
	}
	return nil
}

// checkInfo: the .info is a JSON object that names its version, and its
// Time, when there is one, is a date-time with an offset.
func checkInfo(version string, f *os.File) error {
	raw, err := io.ReadAll(io.LimitReader(f, MaxInfoBytes+1))
	if err != nil {
		return refuse(500, "could not read a stored file back: %s", err)
	}
	wrong := refuse(400, `the .info must be a JSON object with "Version": "%s"`, version)
	if len(bytes.TrimSpace(raw)) == 0 {
		return wrong
	}
	var any json.RawMessage
	if err := json.Unmarshal(raw, &any); err != nil {
		return refuse(400, "the .info is not JSON: %s", err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return wrong
	}
	if text, ok := scalarText(object["Version"]); !ok || text != version {
		return wrong
	}
	if rawTime, present := object["Time"]; present {
		text, _ := scalarText(rawTime)
		if !offsetDateTime(text) {
			return refuse(400, "the .info's Time is not an RFC 3339 time: %s", text)
		}
	}
	return nil
}

// scalarText is the text of a JSON string, number or boolean. ok is false
// for a missing value, null, an object or an array; a JSON null reads "null".
func scalarText(raw json.RawMessage) (text string, ok bool) {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0:
		return "", false
	case raw[0] == '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", false
		}
		return s, true
	case raw[0] == '{' || raw[0] == '[':
		return "", false
	case string(raw) == "null":
		return "null", false
	}
	return string(raw), true
}

// offsetDateTime says whether text is an ISO-8601 date-time with an offset,
// as Java's OffsetDateTime.parse reads it: "Z" or "+01:00", the seconds may
// be left out, a fraction is allowed.
func offsetDateTime(text string) bool {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04Z07:00"} {
		if _, err := time.Parse(layout, text); err == nil {
			return true
		}
	}
	return false
}

const zipPrefix = "invalid module zip: "

// checkZip applies the go command's own checks (golang.org/x/mod/zip) and
// reads every file once, so a wrong size or CRC is found. It returns the
// SHA-256 of the root go.mod, or "" when the zip has none: a zip without
// go.mod is valid.
func checkZip(modulePath, version string, f *os.File) (goModSHA256 string, err error) {
	cf, err := modzip.CheckZip(module.Version{Path: modulePath, Version: version}, f.Name())
	if err == nil {
		err = cf.Err()
	}
	if err != nil {
		return "", refuse(400, zipPrefix+"%s", err)
	}
	sum, err := readZip(modulePath, version, f, true)
	if err != nil {
		return "", refuse(400, zipPrefix+"%s", err)
	}
	return sum, nil
}

// readZip opens the zip and returns the SHA-256 of its root go.mod ("" when
// there is none). With whole set it also reads every other file to its end
// and refuses an empty zip. Memory stays small: files are read through a buffer.
func readZip(modulePath, version string, f *os.File, whole bool) (goModSHA256 string, err error) {
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	z, err := zip.NewReader(f, st.Size())
	if err != nil {
		return "", fmt.Errorf("not a readable zip: %w", err)
	}
	if whole && len(z.File) == 0 {
		return "", errors.New("the zip holds no files")
	}
	rootGoMod := modulePath + "@" + version + "/go.mod"
	for _, zf := range z.File {
		isGoMod := zf.Name == rootGoMod
		if strings.HasSuffix(zf.Name, "/") || !whole && !isGoMod {
			continue
		}
		if zf.Method != zip.Store && zf.Method != zip.Deflate {
			return "", fmt.Errorf("entry '%s' uses compression method %d; only stored and deflate are allowed", zf.Name, zf.Method)
		}
		rc, err := zf.Open()
		if err != nil {
			return "", fmt.Errorf("entry '%s' is corrupt: %w", zf.Name, err)
		}
		h := sha256.New()
		// One byte past the declared size is enough to see a file that is too long.
		n, err := io.Copy(h, io.LimitReader(rc, int64(zf.UncompressedSize64)+1))
		rc.Close()
		switch {
		case n > int64(zf.UncompressedSize64):
			return "", fmt.Errorf("entry '%s' holds more than its declared size", zf.Name)
		case errors.Is(err, zip.ErrChecksum) || errors.Is(err, io.ErrUnexpectedEOF) || err == nil && n != int64(zf.UncompressedSize64):
			return "", fmt.Errorf("entry '%s' does not match its declared size and CRC", zf.Name)
		case err != nil:
			return "", fmt.Errorf("entry '%s' is corrupt: %w", zf.Name, err)
		}
		if isGoMod {
			goModSHA256 = hex.EncodeToString(h.Sum(nil))
		}
	}
	return goModSHA256, nil
}
