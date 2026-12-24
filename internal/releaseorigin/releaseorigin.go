// Package releaseorigin keeps which release produced which released version:
// one durable event listener that fills the table release_origin, and one
// read route (java-surface.md, 15.6 and 15.7).
//
// The listener consumes qits-ci's SoftwareRelease events, and qits-githost's
// RepositoryRenamed for the names in rename.go. The handler writes
// to the artifacts database; the claim of the event is in the eventstream
// database. The two do not commit together: the row commits first. A crash
// between them delivers the event again, and the upsert makes that harmless.
// The order of events does not matter either.
//
// # The consumer id and the replay
//
// The listener reads the whole qits-events log once from the start: a consumer
// id with no watermark in the eventstream database is a new consumer. It was
// "artifacts-release-origins", the Java listener's id, until the project of a
// release was recorded too (qits-5116). The id then changed to
// "artifacts-release-origins-2" for one reason: to read the log again and fill
// the project of the rows that had none. "-3" did the same for the repository's
// id, and reads the renames of the past (qits-5162). The old ids' watermarks and
// claims stay in the eventstream database; nothing reads them.
//
// A replayed row has the time of the replay as recorded_at. A release whose
// event is no longer in the log has no row.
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
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
)

// ConsumerID keys the listener's claims and watermark in the eventstream
// database. It is storage: a new value is a new consumer, which reads the whole
// log again. So change it only for that, when a new column has to be filled
// from the events already read, as the "-2" did for project_slug and the "-3"
// for repository_id. Never take a former value again: its watermark is still
// there.
const ConsumerID = "artifacts-release-origins-3"

// EventName is the event qits-ci publishes for each released artifact.
const EventName = "SoftwareRelease"

// Events are the names the listener reads.
var Events = []string{EventName, RenameEventName}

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
		Names:           Events,
		ReplayFromEpoch: true,
		Selects: func(f eventstream.Frame) bool {
			if f.Name == RenameEventName {
				_, ok := readRename(d, f)
				return ok
			}
			_, ok := read(d, f)
			return ok
		},
		// tx is the claim in the eventstream database. The row goes to the
		// artifacts database, so tx is not used.
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var record func() error
			if f.Name == RenameEventName {
				r, ok := readRename(d, f)
				if !ok {
					return nil
				}
				record = func() error { return RecordRename(ctx, d, r) }
			} else {
				o, ok := read(d, f)
				if !ok {
					return nil
				}
				record = func() error { return Record(ctx, d, o) }
			}
			// An error leaves the event owed: the next sweep tries again.
			// A value the database can never take is settled with a warning
			// instead: a database that counts bytes, not characters
			// (SQL_ASCII), refuses values unstorable() lets through.
			err := record()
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
	// ProjectSlug is the project of the repository; nil when the event names
	// none. It says nothing without a repository: Record leaves it out then.
	ProjectSlug *string
	// RepositoryID is the repository's id on the git host, which a rename
	// keeps; nil when the event names none. Like the project, it says nothing
	// without a repository.
	RepositoryID *string
}

// payload holds the fields read from a SoftwareRelease. Every field may be
// absent; other fields are not read.
type payload struct {
	RepoName                  text `json:"repoName"`
	RepoID                    text `json:"repoId"`
	ProjectID                 text `json:"projectId"` // the project's slug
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
		string(p.ReleaseRequestQualifiedID), string(p.RepoName), string(p.ProjectID))
	if !ok {
		return Origin{}, false
	}
	o.RepositoryID = optional(string(p.RepoID))
	if why := unstorable(o); why != "" {
		// The table can never take this event. An error would deliver it
		// again for ever and stop the consumer behind it, so it is settled.
		d.Log.Warn(fmt.Sprintf("%s %s cannot be stored and is skipped: %s", f.Name, f.ID, why))
		return Origin{}, false
	}
	return o, true
}

// The column widths of release_origin (migrations/V1100, V1900, V1902), in characters.
const (
	maxPackageType = 32
	maxPackageName = 1024
	maxVersion     = 128
	maxOrigin      = 255 // release_request_qualified_id, repository_name, project_slug and repository_id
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
		{"projectId", o.ProjectSlug, maxOrigin},
		{"repoId", o.RepositoryID, maxOrigin},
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

// normalise trims all six values and lower-cases the type. ok is false
// when the type, the name or the version is blank, or when both the release
// request and the repository are blank: a project alone names no origin.
func normalise(packageType, packageName, version, request, repository, project string) (Origin, bool) {
	o := Origin{
		PackageType:               strings.ToLower(strip(packageType)),
		PackageName:               strip(packageName),
		Version:                   strip(version),
		ReleaseRequestQualifiedID: optional(request),
		RepositoryName:            optional(repository),
		ProjectSlug:               optional(project),
	}
	if o.PackageType == "" || o.PackageName == "" || o.Version == "" ||
		(o.ReleaseRequestQualifiedID == nil && o.RepositoryName == nil) {
		return Origin{}, false
	}
	return o, true
}

// Record stores one release. A second call for the same coordinates fills a
// column that is still null and changes nothing else. The project and the id are
// recorded only with their repository, so a row never pairs a repository with
// the project of another event.
func Record(ctx context.Context, d *app.Deps, o Origin) error {
	if o.RepositoryName == nil {
		o.ProjectSlug, o.RepositoryID = nil, nil
	}
	return d.Queries().ReleaseOriginRecord(ctx, store.ReleaseOriginRecordParams{
		PackageType:               o.PackageType,
		PackageName:               o.PackageName,
		Version:                   o.Version,
		ReleaseRequestQualifiedID: o.ReleaseRequestQualifiedID,
		RepositoryName:            o.RepositoryName,
		ProjectSlug:               o.ProjectSlug,
		RepositoryID:              o.RepositoryID,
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
