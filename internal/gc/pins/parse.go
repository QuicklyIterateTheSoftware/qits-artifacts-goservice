package pins

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode"
)

// The parsers below read one source's answer. The HTTP readers and the
// supplied documents both go through them, so the two ways cannot disagree.
// origin is the URL read, or "the supplied document".
//
// Every refusal is a sentence of the Java service, letter for letter
// (CdHttpDeploymentPins, CiHttpDaemonPins, MaintenanceHttpDependencyPins,
// LaunchImagePins). A shape a parser does not know fails the whole source:
// guessing is how a pinned artifact gets deleted.

// The service names in the sentences. They are history names, kept on the
// wire: the applications are qits-deployments and qits-maintenance today.
const (
	serviceDeployments = "qits-platform-deployments"
	serviceCI          = "qits-ci"
	serviceMaintenance = "qits-platform-maintenance"
	serviceWorkspaces  = "qits-workspaces"
	serviceProjects    = "qits-projects"
)

// applicationPin is one application with the image tags its deployments pin.
type applicationPin struct {
	application string
	shas        []string
}

// daemonPin is the CI daemon ladder: the pinned version and the one before.
type daemonPin struct {
	name, version, previous, source string
}

// dependencyPin is one reference of a repository manifest on main.
type dependencyPin struct {
	ecosystem, name, version string
}

// launchPin is one image a service would start today.
type launchPin struct {
	image, version string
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

// parseDaemon reads the answer of the retired GET /ci/api/daemon, as an older
// orchestrator still supplies it (qits-3878):
//
//	{"daemonName":"qits-ci-daemon","daemonVersion":"…","previousDaemonVersion":"…","source":"adopted"}
//
// No member is required: a blank version is the answer "no daemon is pinned".
func parseDaemon(doc any, origin string) (daemonPin, error) {
	if _, ok := doc.(map[string]any); !ok {
		return daemonPin{}, errors.New(serviceCI + " answered a non-object body for " + origin)
	}
	text := func(name string) string {
		value, there := field(doc, name)
		if !there {
			return ""
		}
		return asText(value)
	}
	return daemonPin{
		name: text("daemonName"), version: text("daemonVersion"),
		previous: text("previousDaemonVersion"), source: text("source"),
	}, nil
}

// ecosystems are the kinds of dependency pin this store can file.
var ecosystems = map[string]bool{"maven": true, "npm": true, "docker": true, "daemon": true, "go": true}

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
