package mirror

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// ImagePin is one pinned container image name (host stripped) and tag.
type ImagePin struct {
	Name    string
	Version string
}

// ImagePins is the set of image pins sent by POST .../gc/sweep (or Absent).
type ImagePins struct {
	Supplied bool
	Images   []ImagePin
}

// SweepRequest is the parsed POST /.../gc/sweep body.
type SweepRequest struct {
	Pins   ImagePins
	DryRun bool
}

// MirrorTagRef identifies one cached OCI mirror tag: repository/image:tag.
type MirrorTagRef struct {
	Repository string
	Image      string
	Tag        string
}

func (r MirrorTagRef) Identity() string {
	return r.Image + ":" + r.Tag
}

// ParseSweepRequest parses the JSON body of POST .../gc/sweep.
// Absent or blank body yields absent pins (window rule) and dryRun=false.
// Explicit empty pins.images: [] is rejected (400).
func ParseSweepRequest(raw []byte) (SweepRequest, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return SweepRequest{}, nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return SweepRequest{}, fmt.Errorf("the body is not a JSON object: %w", err)
	}
	if root == nil {
		return SweepRequest{}, errors.New("the body is a JSON object, or absent")
	}

	var dryRun bool
	if drRaw, ok := root["dryRun"]; ok && string(bytes.TrimSpace(drRaw)) != "null" {
		if err := json.Unmarshal(drRaw, &dryRun); err != nil {
			return SweepRequest{}, fmt.Errorf("dryRun must be true or false: %w", err)
		}
	}

	pins, err := parsePins(root["pins"])
	if err != nil {
		return SweepRequest{}, err
	}
	return SweepRequest{Pins: pins, DryRun: dryRun}, nil
}

func parsePins(pinsRaw json.RawMessage) (ImagePins, error) {
	if len(pinsRaw) == 0 || string(bytes.TrimSpace(pinsRaw)) == "null" {
		return ImagePins{}, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(pinsRaw, &obj); err != nil || obj == nil {
		return ImagePins{}, errors.New(`pins must be an object, as in {"images":[...]}`)
	}
	imgsRaw, ok := obj["images"]
	if !ok || string(bytes.TrimSpace(imgsRaw)) == "null" {
		return ImagePins{}, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(imgsRaw, &entries); err != nil || entries == nil {
		return ImagePins{}, errors.New("pins.images must be an array")
	}
	if len(entries) == 0 {
		return ImagePins{}, errors.New("pins.images is empty, which would condemn every cached tag; leave pins.images out when the pins could not be read")
	}
	out := make([]ImagePin, 0, len(entries))
	for i, itemRaw := range entries {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(itemRaw, &item); err != nil || item == nil {
			return ImagePins{}, fmt.Errorf("pins.images[%d] must be {\"name\":...,\"version\":...}", i)
		}
		var name, version string
		if err := json.Unmarshal(item["name"], &name); err != nil || item["name"] == nil {
			return ImagePins{}, fmt.Errorf("pins.images[%d].name must be a string", i)
		}
		if err := json.Unmarshal(item["version"], &version); err != nil || item["version"] == nil {
			return ImagePins{}, fmt.Errorf("pins.images[%d].version must be a string", i)
		}
		if err := validatePin(name, version); err != nil {
			return ImagePins{}, fmt.Errorf("pins.images[%d]: %w", i, err)
		}
		out = append(out, ImagePin{Name: name, Version: version})
	}
	return ImagePins{Supplied: true, Images: out}, nil
}

// ParseConfigPin parses one "<name>:<tag>" entry from configuration.
func ParseConfigPin(entry string) (ImagePin, error) {
	trimmed := strings.TrimSpace(entry)
	colon := strings.LastIndexByte(trimmed, ':')
	slash := strings.LastIndexByte(trimmed, '/')
	if colon <= slash || colon == len(trimmed)-1 {
		return ImagePin{}, fmt.Errorf("an image pin is name:tag, got %q", entry)
	}
	name, version := trimmed[:colon], trimmed[colon+1:]
	if err := validatePin(name, version); err != nil {
		return ImagePin{}, err
	}
	return ImagePin{Name: name, Version: version}, nil
}

func validatePin(name, version string) error {
	if strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) ||
		strings.ContainsAny(name, ":@") || strings.HasPrefix(name, "/") ||
		strings.HasSuffix(name, "/") || strings.Contains(name, "//") {
		return fmt.Errorf("invalid image name %q", name)
	}
	if strings.TrimSpace(version) == "" || version != strings.TrimSpace(version) {
		return fmt.Errorf("invalid image tag %q", version)
	}
	for _, r := range version {
		if unicode.IsSpace(r) {
			return fmt.Errorf("invalid image tag %q", version)
		}
	}
	return nil
}

// ResolveMirrorTag maps an image pin onto its cached (repository, image, tag) tuple.
func ResolveMirrorTag(pin ImagePin, mirrorRepos map[string]bool, hubRepo string) (MirrorTagRef, bool) {
	name := pin.Name
	if slash := strings.IndexByte(name, '/'); slash > 0 {
		prefix := name[:slash]
		if mirrorRepos[prefix] {
			img := normalizeTagImage(prefix, hubRepo, name[slash+1:])
			return MirrorTagRef{Repository: prefix, Image: img, Tag: pin.Version}, true
		}
	}
	if hubRepo == "" {
		return MirrorTagRef{}, false
	}
	return MirrorTagRef{
		Repository: hubRepo,
		Image:      normalizeTagImage(hubRepo, hubRepo, name),
		Tag:        pin.Version,
	}, true
}

func normalizeTagImage(repository, hubRepo, image string) string {
	if repository != hubRepo || strings.ContainsRune(image, '/') {
		return image
	}
	return "library/" + image
}

func readLimitedBody(r io.Reader, maxBytes int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, errors.New("request body exceeds limit")
	}
	return raw, nil
}
