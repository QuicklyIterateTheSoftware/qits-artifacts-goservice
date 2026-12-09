// Package releaseorigin keeps which release produced which released version:
// one durable event listener that fills the table release_origin, and one
// read route (java-surface.md, 15.6 and 15.7).
//
// The listener consumes qits-ci's SoftwareRelease events. The handler writes
// to the artifacts database; the claim of the event is in the eventstream
// database. The two do not commit together: the row commits first. A crash
// between them delivers the event again, and the upsert makes that harmless.
// The order of events does not matter either.
//
// # The consumer id and the replay
//
// The consumer id stays "artifacts-release-origins", the Java listener's id.
// The Go service has a fresh eventstream database, so it has no watermark:
// it reads the whole qits-events log once from the start, like a new Java
// consumer. It ends with the same rows as the Java service for every
// SoftwareRelease that is still in the log, and for all later ones.
//
// Two differences remain:
//
//   - recorded_at of a replayed row is the time of the replay, not the time
//     the Java service first recorded it;
//   - a row whose event is no longer in the log is missing.
//
// Both are closed by the copy from the Java service (javacopy.go) while the
// upstream is on, or by one SQL copy of the six-column table at the cutover.
package releaseorigin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-eventstream-golib"
)

// ConsumerID keys the listener's claims and watermark in the eventstream
// database. It is storage: never rename it. A new value is a new consumer,
// which reads the whole log again.
const ConsumerID = "artifacts-release-origins"

// EventName is the event qits-ci publishes for each released artifact.
const EventName = "SoftwareRelease"

// Family is this package's entry in internal/families.
func Family() app.Family {
	return app.Family{Name: "releaseorigin", Register: Register, Listeners: Listeners}
}

// Listeners returns the family's one durable listener. It starts at the
// beginning of the log: recording an origin has no side effect, so the whole
// release history is wanted.
func Listeners(d *app.Deps) []eventstream.Listener {
	return []eventstream.Listener{{
		ConsumerID:      ConsumerID,
		Names:           []string{EventName},
		ReplayFromEpoch: true,
		Selects: func(f eventstream.Frame) bool {
			_, ok := read(d, f)
			return ok
		},
		// tx is the claim in the eventstream database. The row goes to the
		// artifacts database, so tx is not used.
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			o, ok := read(d, f)
			if !ok {
				return nil
			}
			// An error leaves the event owed: the next sweep tries again.
			// A value the database can never take is settled with a warning
			// instead: a database that counts bytes, not characters
			// (SQL_ASCII), refuses values unstorable() lets through.
			err := Record(ctx, d, o)
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && (pgErr.Code == "22001" || pgErr.Code == "22021") {
				d.Log.Warn(fmt.Sprintf("%s %s cannot be stored and is skipped: %s", f.Name, f.ID, pgErr.Message))
				return nil
			}
			return err
		},
	}}
}

// Origin is one release as an event names it, already normalised.
type Origin struct {
	PackageType, PackageName, Version string
	// ReleaseRequestQualifiedID and RepositoryName: nil when the release
	// had none. Never both nil.
	ReleaseRequestQualifiedID, RepositoryName *string
}

// payload holds the fields read from a SoftwareRelease. Every field may be
// absent; other fields (repoId, projectId) are not read.
type payload struct {
	RepoName                  text `json:"repoName"`
	Version                   text `json:"version"`
	PackageType               text `json:"packageType"`
	PackageName               text `json:"packageName"`
	ReleaseRequestQualifiedID text `json:"releaseRequestQualifiedId"`
}

// text is a JSON string. Like the Java service's reader, it also takes a
// number or a boolean as its text, and null as "".
type text string

func (s *text) UnmarshalJSON(raw []byte) error {
	switch {
	case len(raw) == 0 || string(raw) == "null":
		*s = ""
	case raw[0] == '"':
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		*s = text(v)
	case raw[0] == '{' || raw[0] == '[':
		return errors.New("an object or a list where a string is expected")
	default:
		*s = text(raw)
	}
	return nil
}

// read decodes and normalises the event. ok is false when there is nothing
// to record: the payload is unreadable (logged), a coordinate is missing,
// the event names neither a release request nor a repository, or a value
// does not fit its column (logged). Such an event is settled: reading it
// again would give the same answer.
func read(d *app.Deps, f eventstream.Frame) (Origin, bool) {
	var p payload
	if err := f.Decode(&p); err != nil {
		d.Log.Warn(fmt.Sprintf("%s %s has an unreadable payload: %v", f.Name, f.ID, err))
		return Origin{}, false
	}
	o, ok := normalise(string(p.PackageType), string(p.PackageName), string(p.Version),
		string(p.ReleaseRequestQualifiedID), string(p.RepoName))
	if !ok {
		return Origin{}, false
	}
	if why := unstorable(o); why != "" {
		// The table can never take this event. An error would deliver it
		// again for ever and stop the consumer behind it, so it is settled.
		d.Log.Warn(fmt.Sprintf("%s %s cannot be stored and is skipped: %s", f.Name, f.ID, why))
		return Origin{}, false
	}
	return o, true
}

// The column widths of release_origin (migrations/V1100), in characters.
const (
	maxPackageType = 32
	maxPackageName = 1024
	maxVersion     = 128
	maxOrigin      = 255 // release_request_qualified_id and repository_name
)

// unstorable says why Postgres would refuse the origin on every attempt:
// a value longer than its column, or one with a NUL character. It names the
// field and the lengths, never the value. "" means the origin can be stored.
func unstorable(o Origin) string {
	for _, c := range []struct {
		field string
		value *string
		max   int
	}{
		{"packageType", &o.PackageType, maxPackageType},
		{"packageName", &o.PackageName, maxPackageName},
		{"version", &o.Version, maxVersion},
		{"releaseRequestQualifiedId", o.ReleaseRequestQualifiedID, maxOrigin},
		{"repoName", o.RepositoryName, maxOrigin},
	} {
		if c.value == nil {
			continue
		}
		// varchar(n) counts characters, not bytes.
		if n := utf8.RuneCountInString(*c.value); n > c.max {
			return fmt.Sprintf("%s has %d characters, the column takes %d", c.field, n, c.max)
		}
		if strings.ContainsRune(*c.value, 0) {
			return c.field + " has a NUL character"
		}
	}
	return ""
}

// normalise trims all five values and lower-cases the type. ok is false
// when the type, the name or the version is blank, or when both the release
// request and the repository are blank.
func normalise(packageType, packageName, version, request, repository string) (Origin, bool) {
	o := Origin{
		PackageType:               strings.ToLower(strip(packageType)),
		PackageName:               strip(packageName),
		Version:                   strip(version),
		ReleaseRequestQualifiedID: optional(request),
		RepositoryName:            optional(repository),
	}
	if o.PackageType == "" || o.PackageName == "" || o.Version == "" ||
		(o.ReleaseRequestQualifiedID == nil && o.RepositoryName == nil) {
		return Origin{}, false
	}
	return o, true
}

// Record stores one release. A second call for the same coordinates fills a
// column that is still null and changes nothing else.
func Record(ctx context.Context, d *app.Deps, o Origin) error {
	return d.Queries().ReleaseOriginRecord(ctx, store.ReleaseOriginRecordParams{
		PackageType:               o.PackageType,
		PackageName:               o.PackageName,
		Version:                   o.Version,
		ReleaseRequestQualifiedID: o.ReleaseRequestQualifiedID,
		RepositoryName:            o.RepositoryName,
		RecordedAt:                pgtype.Timestamptz{Time: d.Clock(), Valid: true},
	})
}

// strip removes leading and trailing white space, as Java's String.strip
// does: Unicode spaces but not the no-break spaces, plus the control
// characters tab to carriage return and U+001C to U+001F.
func strip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch {
		case r == ' ' || r == ' ' || r == ' ':
			return false
		case r >= '\t' && r <= '\r', r >= '\u001c' && r <= '\u001f':
			return true
		}
		return unicode.Is(unicode.Z, r)
	})
}

// optional is the stripped value, or nil when it is blank.
func optional(s string) *string {
	if s = strip(s); s == "" {
		return nil
	}
	return &s
}
