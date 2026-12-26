// Package settings holds the configuration of the garbage collection
// (java-surface.md, Part 16 section 5). The GC, the purge and the pin
// readers all read it from here.
//
// The environment names are the Java service's MicroProfile names: the key
// in upper case, every other character an underscore. The "cd" in the
// deployments keys is history: a rename would silently lose an override.
package settings

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Policy is what a repository type's GC does.
type Policy string

const (
	// Own: the one engine (keep pins, keep the last 2 releases, delete the rest).
	Own Policy = "own"
	// Pinned: what a pin names stays and the rest goes after the grace
	// period; no window, and no releases kept by number. Only ci-baselines.
	Pinned Policy = "pinned"
	// Excluded: nothing of the type is ever deleted.
	Excluded Policy = "excluded"
)

// TypeEntry is the configuration of one repository type.
type TypeEntry struct {
	Strategy Policy
	// Window is how long an unpinned identity stays after its last read.
	// Nil: not set (allowed for an excluded type only).
	Window *time.Duration
}

// PinSource is one service the GC reads pins from.
type PinSource struct {
	// BaseURL is the service's API base, e.g. https://projects.qits.<domain>/projects/api.
	BaseURL string
	// Timeout is the limit of one read.
	Timeout time.Duration
}

// Settings is every GC setting.
type Settings struct {
	// Grace is the grace period (QITS_ARTIFACTS_GC_BLOB_GRACE_PERIOD, PT6H):
	// nothing younger is deleted, whatever the plan says.
	Grace time.Duration
	// Types is the configuration per type, by wire name ("oci-images").
	Types map[string]TypeEntry
	// The five pin sources. qits-ci's daemon pin was the fifth until qits-ci
	// retired (qits-3878); qits-system's runner image pins are the fifth
	// since qits-4786.
	Deployments, Maintenance, Workspaces, Projects, System PinSource
	// GoModulePrefix is the prefix of the platform's own Go modules
	// (config.Config.GoModulePrefix). The SBOM keep rule maps a Go SBOM to a module with it.
	// Empty: no Go module counts as present.
	GoModulePrefix string
}

// DefaultGrace is the Java service's grace period.
const DefaultGrace = 6 * time.Hour

// DefaultPinTimeout is the limit of one pin read.
const DefaultPinTimeout = 10 * time.Second

// Defaults are the shipped values for a platform domain.
func Defaults(domain string) Settings {
	zero := func() *time.Duration { d := time.Duration(0); return &d }
	own := func() TypeEntry { return TypeEntry{Strategy: Own, Window: zero()} }
	source := func(app string) PinSource {
		return PinSource{BaseURL: "https://" + app + ".qits." + domain + "/" + app + "/api", Timeout: DefaultPinTimeout}
	}
	s := Settings{
		Grace: DefaultGrace,
		Types: map[string]TypeEntry{
			"oci-images": own(), "npm-packages": own(), "maven-packages": own(), "daemon-binaries": own(),
			"docs": own(), "sboms": own(), "go-modules": own(), "apk-packages": own(),
			"ci-screenshots": {Strategy: Excluded}, "ci-videos": {Strategy: Excluded}, "ci-baselines": {Strategy: Pinned},
		},
		Deployments: source("deployments"), Maintenance: source("maintenance"),
		Workspaces: source("workspaces"), Projects: source("projects"), System: source("system"),
	}
	if domain != "" {
		s.GoModulePrefix = "qits." + domain
	}
	return s
}

// FromEnv reads the settings from the environment, on top of Defaults.
// goModulePrefix is the prefix the store takes Go modules under.
func FromEnv(domain, goModulePrefix string) (Settings, error) {
	s := Defaults(domain)
	s.GoModulePrefix = goModulePrefix
	var err error
	fail := func(name string, e error) {
		if e != nil && err == nil {
			err = fmt.Errorf("gc settings: %s: %w", name, e)
		}
	}
	env := func(name string) string { return strings.TrimSpace(os.Getenv(name)) }
	if v := env("QITS_ARTIFACTS_GC_BLOB_GRACE_PERIOD"); v != "" {
		d, e := ParseISO(v)
		fail("QITS_ARTIFACTS_GC_BLOB_GRACE_PERIOD", e)
		s.Grace = d
	}
	for _, p := range []struct {
		key string
		at  *PinSource
	}{{"CD", &s.Deployments}, {"MAINTENANCE", &s.Maintenance}, {"WORKSPACES", &s.Workspaces}, {"PROJECTS", &s.Projects}, {"SYSTEM", &s.System}} {
		if v := env("QITS_ARTIFACTS_GC_PINS_" + p.key + "_BASE_URL"); v != "" {
			p.at.BaseURL = strings.TrimRight(v, "/")
		}
		if v := env("QITS_ARTIFACTS_GC_PINS_" + p.key + "_TIMEOUT"); v != "" {
			d, e := ParseISO(v)
			fail("QITS_ARTIFACTS_GC_PINS_"+p.key+"_TIMEOUT", e)
			p.at.Timeout = d
		}
	}
	for wire, entry := range s.Types {
		prefix := "QITS_ARTIFACTS_GC_TYPE_" + strings.ToUpper(strings.ReplaceAll(wire, "-", "_"))
		if v := env(prefix + "_STRATEGY"); v != "" {
			// The type's shipped policy says which engine it has.
			engine := Own
			if entry.Strategy == Pinned {
				engine = Pinned
			}
			switch policy := Policy(strings.ToLower(v)); policy {
			case engine, Excluded:
				entry.Strategy = policy
			default:
				fail(prefix+"_STRATEGY", fmt.Errorf("%q is not %s or excluded", v, engine))
			}
		}
		if v := env(prefix + "_WINDOW"); v != "" {
			d, e := ParseISO(v)
			fail(prefix+"_WINDOW", e)
			entry.Window = &d
		}
		s.Types[wire] = entry
	}
	if v := env("QITS_ARTIFACTS_GO_INTERNAL_MODULE_PREFIX"); v != "" {
		s.GoModulePrefix = v
	}
	return s, err
}

// Of returns the configuration of a type by wire name. A type with no entry
// is an error, not a default (GcTypeConfig.of).
func (s Settings) Of(wire string) (TypeEntry, error) {
	entry, ok := s.Types[wire]
	if !ok {
		return TypeEntry{}, fmt.Errorf("no garbage collection policy configured for %s; set qits.artifacts.gc.type.%s.strategy (own or excluded)", wire, wire)
	}
	return entry, nil
}

// RequireWindow returns the window of a type, or Java's error sentence.
func (s Settings) RequireWindow(wire string) (time.Duration, error) {
	entry, err := s.Of(wire)
	if err != nil {
		return 0, err
	}
	if entry.Window == nil {
		return 0, fmt.Errorf("no window configured for %s; set qits.artifacts.gc.type.%s.window to an ISO-8601 duration such as P30D", wire, wire)
	}
	return *entry.Window, nil
}

// ISO writes a duration as the reports do (GcPlanner.iso): zero is "P0D", a
// whole number of days is "P<n>D", anything else is Java's Duration.toString
// ("PT6H", "PT1H30M", "PT0.5S").
func ISO(d time.Duration) string {
	if d == 0 {
		return "P0D"
	}
	if d > 0 && d%(24*time.Hour) == 0 {
		return "P" + strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "D"
	}
	return javaDuration(d)
}

// javaDuration is java.time.Duration.toString for a non-zero duration.
func javaDuration(d time.Duration) string {
	var b strings.Builder
	b.WriteString("PT")
	neg := d < 0
	if neg {
		d = -d
	}
	sign := func() {
		if neg {
			b.WriteByte('-')
		}
	}
	hours := d / time.Hour
	minutes := (d % time.Hour) / time.Minute
	nanos := d % time.Minute
	if hours != 0 {
		sign()
		b.WriteString(strconv.FormatInt(int64(hours), 10) + "H")
	}
	if minutes != 0 {
		sign()
		b.WriteString(strconv.FormatInt(int64(minutes), 10) + "M")
	}
	if nanos != 0 {
		sign()
		secs := nanos / time.Second
		frac := nanos % time.Second
		b.WriteString(strconv.FormatInt(int64(secs), 10))
		if frac != 0 {
			b.WriteString("." + strings.TrimRight(fmt.Sprintf("%09d", int64(frac)), "0"))
		}
		b.WriteByte('S')
	}
	return b.String()
}

// ParseISO reads an ISO-8601 duration as the Java configuration takes it:
// "P0D", "P30D", "PT6H", "PT10S", "P1DT12H", "PT0.5S". It also takes Go's
// "6h" and "10s". A negative duration is refused.
func ParseISO(v string) (time.Duration, error) {
	text := strings.ToUpper(strings.TrimSpace(v))
	bad := fmt.Errorf("%q is not an ISO-8601 duration such as PT6H or P30D", v)
	if !strings.HasPrefix(text, "P") {
		d, err := time.ParseDuration(strings.ToLower(text))
		if err != nil || d < 0 {
			return 0, bad
		}
		return d, nil
	}
	text = text[1:]
	date, clock, hasClock := strings.Cut(text, "T")
	if date == "" && (!hasClock || clock == "") {
		return 0, bad
	}
	var total time.Duration
	read := func(part string, units map[byte]time.Duration, fraction bool) bool {
		for part != "" {
			i := 0
			for i < len(part) && (part[i] >= '0' && part[i] <= '9' || part[i] == '.') {
				i++
			}
			if i == 0 || i == len(part) {
				return false
			}
			unit, ok := units[part[i]]
			if !ok {
				return false
			}
			number := part[:i]
			if strings.Contains(number, ".") {
				if !fraction || part[i] != 'S' {
					return false
				}
				f, err := strconv.ParseFloat(number, 64)
				if err != nil {
					return false
				}
				total += time.Duration(f * float64(unit))
			} else {
				n, err := strconv.ParseInt(number, 10, 64)
				if err != nil {
					return false
				}
				total += time.Duration(n) * unit
			}
			part = part[i+1:]
		}
		return true
	}
	if !read(date, map[byte]time.Duration{'D': 24 * time.Hour}, false) {
		return 0, bad
	}
	if hasClock && !read(clock, map[byte]time.Duration{'H': time.Hour, 'M': time.Minute, 'S': time.Second}, true) {
		return 0, bad
	}
	return total, nil
}
