package pins

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// The parsers below read one source's answer. The HTTP readers and the
// supplied documents both go through them, so the two ways cannot disagree.
// origin is the URL read, or "the supplied document".
//
// Every refusal is a sentence of the Java service, letter for letter
// (CdHttpDeploymentPins, MaintenanceHttpDependencyPins,
// LaunchImagePins). A shape a parser does not know fails the whole source:
// guessing is how a pinned artifact gets deleted.

// The service names in the sentences. They are history names, kept on the
// wire: the applications are qits-deployments and qits-maintenance today.
const (
	serviceDeployments = "qits-platform-deployments"
	serviceMaintenance = "qits-platform-maintenance"
	serviceWorkspaces  = "qits-workspaces"
	serviceProjects    = "qits-projects"
	serviceSystem      = "qits-system"
	serviceGithost     = "qits-githost"
	serviceNodes       = "nodes-control"
)

// applicationPin is one application with the image tags its deployments pin.
type applicationPin struct {
	application string
	shas        []string
}

// dependencyPin is one reference of a repository manifest on main.
type dependencyPin struct {
	ecosystem, name, version string
}

// launchPin is one image a service would start today.
type launchPin struct {
	image, version string
}

// runnerPin is one runner image a target is pinned to or runs. targets and
// service decide nothing; they are only counted for the report.
type runnerPin struct {
	image, version string
	targets        int
	service        bool
}

// decode parses one JSON document. Numbers keep their text. An empty
// document is nil, which every parser refuses as "a non-object body" (as
// Jackson's missing node).
func decode(raw []byte) (any, error) {
	if len(bytes.TrimFunc(raw, unicode.IsSpace)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("the answer holds more than one JSON document")
	}
	return doc, nil
}

// field is a member of a JSON object; there is false when v is no object,
// the member is absent, or it is null.
func field(v any, name string) (value any, there bool) {
	object, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	value, ok = object[name]
	return value, ok && value != nil
}

// asText is a JSON value as text (Jackson's asText): a string as it is, a
// number and a boolean by their text, an object or an array as "".
func asText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	case nil:
		return "null"
	}
	return ""
}

// trim cuts what Java's String.trim cuts: every character up to the space.
func trim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

// required is a member as trimmed text; ok is false when it is absent, null
// or empty.
func required(v any, name string) (text string, ok bool) {
	value, there := field(v, name)
	if !there {
		return "", false
	}
	text = trim(asText(value))
	return text, text != ""
}

// parseDeployments reads the answer of GET /deployments/api/pins:
//
//	{"pins":[{"applicationName":"qits-ci","shas":["…","…"]}]}
func parseDeployments(doc any, origin string) ([]applicationPin, error) {
	if _, ok := doc.(map[string]any); !ok {
		return nil, errors.New(serviceDeployments + " answered a non-object body for " + origin)
	}
	list, _ := field(doc, "pins")
	rows, ok := list.([]any)
	if !ok {
		return nil, errors.New(serviceDeployments + " answered without a 'pins' array for " + origin)
	}
	pins := make([]applicationPin, 0, len(rows))
	for _, row := range rows {
		name, named := field(row, "applicationName")
		shaList, _ := field(row, "shas")
		shas, listed := shaList.([]any)
		if !named || !listed {
			return nil, errors.New(serviceDeployments + " returned a pin with no applicationName or no shas array")
		}
		pin := applicationPin{application: asText(name)}
		for _, sha := range shas {
			pin.shas = append(pin.shas, asText(sha))
		}
		pins = append(pins, pin)
	}
	return pins, nil
}

// ecosystems are the kinds of dependency pin this store can file.
var ecosystems = map[string]bool{"maven": true, "npm": true, "docker": true, "daemon": true, "go": true, "apk": true}

// parseDependencies reads the answer of GET /maintenance/api/pins:
//
//	{"generatedAt":"…","repositories":[…],"pins":[{"ecosystem":"maven","name":"g:a","version":"…",…}]}
//
// One pin of an ecosystem this store cannot file fails the whole source:
// dropping it would lose a keep without a word.
func parseDependencies(doc any, origin string) ([]dependencyPin, error) {
	if _, ok := doc.(map[string]any); !ok {
		return nil, errors.New(serviceMaintenance + " answered a non-object body for " + origin)
	}
	if repositories, there := field(doc, "repositories"); there {
		if _, ok := repositories.([]any); !ok {
			return nil, errors.New(serviceMaintenance + " answered a non-array 'repositories' for " + origin)
		}
	}
	list, _ := field(doc, "pins")
	rows, ok := list.([]any)
	if !ok {
		return nil, errors.New(serviceMaintenance + " answered without a 'pins' array for " + origin)
	}
	pins := make([]dependencyPin, 0, len(rows))
	for _, row := range rows {
		ecosystem, e := required(row, "ecosystem")
		name, n := required(row, "name")
		version, v := required(row, "version")
		if !e || !n || !v {
			return nil, errors.New(serviceMaintenance + " returned a pin with no ecosystem, name or version")
		}
		if !ecosystems[ecosystem] {
			return nil, errors.New(serviceMaintenance + " returned a pin for an ecosystem this store cannot file: " + ecosystem)
		}
		pins = append(pins, dependencyPin{ecosystem: ecosystem, name: name, version: version})
	}
	return pins, nil
}

// parseLaunches reads the answer of GET /workspaces/api/pins and of
// GET /projects/api/pins:
//
//	{"generatedAt":"…","pins":[{"image":"qits/workspace","version":"…","launches":"workspace"}]}
//
// "launches" decides nothing and is not read.
func parseLaunches(doc any, service, origin string) ([]launchPin, error) {
	if _, ok := doc.(map[string]any); !ok {
		return nil, errors.New(service + " answered a non-object body for " + origin)
	}
	list, _ := field(doc, "pins")
	rows, ok := list.([]any)
	if !ok {
		return nil, errors.New(service + " answered without a 'pins' array for " + origin)
	}
	pins := make([]launchPin, 0, len(rows))
	for _, row := range rows {
		image, i := required(row, "image")
		version, v := required(row, "version")
		if !i || !v {
			return nil, errors.New(service + " returned a pin with no image or no version")
		}
		pins = append(pins, launchPin{image: image, version: version})
	}
	return pins, nil
}

// parseRunnerImages reads the answer of GET /system/api/pins (qits-4786):
//
//	{"generatedAt":"…","pins":[{"image":"qits/qits-system-runner-go","version":"…",
//	  "targets":[{"name":"qits-laptop","reason":"PINNED"}],"service":true}]}
//
// image is "<repository>/<image>" with no registry host and no tag, version
// is the tag: anything else could never match a tag of this store, and a
// pin that matches nothing loses its keep without a word. An empty list is
// an answer: a fleet with no target pins nothing. "targets" and "service"
// decide nothing; they are counted for the report.
func parseRunnerImages(doc any, origin string) ([]runnerPin, error) {
	if _, ok := doc.(map[string]any); !ok {
		return nil, errors.New(serviceSystem + " answered a non-object body for " + origin)
	}
	list, _ := field(doc, "pins")
	rows, ok := list.([]any)
	if !ok {
		return nil, errors.New(serviceSystem + " answered without a 'pins' array for " + origin)
	}
	pins := make([]runnerPin, 0, len(rows))
	for _, row := range rows {
		image, i := required(row, "image")
		version, v := required(row, "version")
		if !i || !v {
			return nil, errors.New(serviceSystem + " returned a pin with no image or no version")
		}
		if !isRepositoryImage(image) {
			return nil, errors.New(serviceSystem + " returned a runner image that is not <repository>/<image>: " + image)
		}
		if strings.ContainsAny(version, ":@/") {
			return nil, errors.New(serviceSystem + " returned a runner image version that is not a tag: " + version)
		}
		pin := runnerPin{image: image, version: version}
		if targets, there := field(row, "targets"); there {
			if named, ok := targets.([]any); ok {
				pin.targets = len(named)
			}
		}
		if service, there := field(row, "service"); there {
			pin.service = service == true
		}
		pins = append(pins, pin)
	}
	return pins, nil
}

// digestText is the one digest a client can pull this store's manifests by.
var digestText = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// parseDigestsInUse reads the images in use by digest (qits-5448), which
// qits-orchestrator adds to the runner images' answer:
//
//	"digests":[{"image":"qits/build-images/release-tools","digest":"sha256:…","targets":[…]}]
//
// The answer is each as "<repository>/<image>@sha256:<hex>". An absent member
// is a caller from before it. A digest this store does not hold is no error:
// the node may know one the registry never had, or lost before it was pinned.
func parseDigestsInUse(doc any) ([]string, error) {
	list, there := field(doc, "digests")
	if !there {
		return nil, nil
	}
	rows, ok := list.([]any)
	if !ok {
		return nil, errors.New(serviceSystem + " answered a non-array 'digests'")
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		image, _ := required(row, "image")
		digest, _ := required(row, "digest")
		if !isRepositoryImage(image) || !digestText.MatchString(digest) {
			return nil, errors.New(serviceSystem + " returned an image in use that is not <repository>/<image> and sha256:<64 hex>: " + image + "@" + digest)
		}
		out = append(out, image+"@"+digest)
	}
	return out, nil
}

// parseNodeImages reads the images of the nodes (qits-5958), which
// qits-orchestrator puts together from the answers of nodes-control:
//
//	{"generatedAt":"…","pins":[{"image":"qits/workspace","version":"…"}],"digests":["sha256:…"]}
//
// A digest has no image name: the node may know the content by another name
// than this store. A digest or tag this store does not hold is no error.
func parseNodeImages(doc any, origin string) ([]launchPin, []string, error) {
	pins, err := parseLaunches(doc, serviceNodes, origin)
	if err != nil {
		return nil, nil, err
	}
	for _, pin := range pins {
		if !isRepositoryImage(pin.image) {
			return nil, nil, errors.New(serviceNodes + " returned an image that is not <repository>/<image>: " + pin.image)
		}
		if strings.ContainsAny(pin.version, ":@/") {
			return nil, nil, errors.New(serviceNodes + " returned an image version that is not a tag: " + pin.version)
		}
	}
	list, _ := field(doc, "digests")
	rows, ok := list.([]any)
	if !ok {
		return nil, nil, errors.New(serviceNodes + " answered without a 'digests' array for " + origin)
	}
	digests := make([]string, 0, len(rows))
	for _, row := range rows {
		digest, _ := row.(string)
		if !digestText.MatchString(digest) {
			return nil, nil, errors.New(serviceNodes + " returned a digest that is not sha256:<64 hex>: " + asText(row))
		}
		digests = append(digests, digest)
	}
	return pins, digests, nil
}

// isRepositoryImage: "<repository>/<image>", every segment non-empty, no
// tag or digest, and a first segment that is no registry host.
func isRepositoryImage(image string) bool {
	segments := strings.Split(image, "/")
	if len(segments) < 2 || strings.ContainsAny(image, ":@") || strings.Contains(segments[0], ".") {
		return false
	}
	for _, s := range segments {
		if s == "" {
			return false
		}
	}
	return true
}
