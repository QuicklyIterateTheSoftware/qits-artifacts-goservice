package explorer

import (
	"strconv"
	"strings"
	"time"
)

// filter is the query filter of the image tag and manifest lists
// (ArtifactListFilters and ArtifactListFilter of the Java service). All
// bounds are inclusive. A nil field is no filter.
type filter struct {
	accessedAfter, accessedBefore *time.Time
	createdAfter, createdBefore   *time.Time
	minSize, maxSize              *int64
	neverAccessed                 *bool
}

// filterCall is a call that has the filter's parameters.
type filterCall interface {
	AccessedAfter() string
	AccessedBefore() string
	CreatedAfter() string
	CreatedBefore() string
	MinSize() string
	MaxSize() string
	NeverAccessed() string
}

// parseFilter reads the filter from the query. The second value is the
// message of the 400 when a value is not valid; the order of the checks is
// the Java service's.
func parseFilter(call filterCall) (filter, string) {
	var f filter
	var problem string
	instant := func(name, v string) *time.Time {
		if problem != "" || strings.TrimSpace(v) == "" {
			return nil
		}
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			problem = name + " must be an ISO-8601 instant"
			return nil
		}
		return &t
	}
	number := func(name, v string) *int64 {
		if problem != "" || strings.TrimSpace(v) == "" {
			return nil
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			problem = name + " must be an integer"
			return nil
		}
		return &n
	}
	f.accessedAfter = instant("accessed-after", call.AccessedAfter())
	f.accessedBefore = instant("accessed-before", call.AccessedBefore())
	f.createdAfter = instant("created-after", call.CreatedAfter())
	f.createdBefore = instant("created-before", call.CreatedBefore())
	f.minSize = number("min-size", call.MinSize())
	f.maxSize = number("max-size", call.MaxSize())
	if v := call.NeverAccessed(); problem == "" && strings.TrimSpace(v) != "" {
		switch {
		case strings.EqualFold(v, "true"):
			yes := true
			f.neverAccessed = &yes
		case strings.EqualFold(v, "false"):
			no := false
			f.neverAccessed = &no
		default:
			problem = "never-accessed must be true or false"
		}
	}
	switch {
	case problem != "":
	case f.minSize != nil && *f.minSize < 0 || f.maxSize != nil && *f.maxSize < 0:
		problem = "size bounds must be non-negative"
	case f.minSize != nil && f.maxSize != nil && *f.minSize > *f.maxSize:
		problem = "min-size must not exceed max-size"
	case f.accessedAfter != nil && f.accessedBefore != nil && f.accessedAfter.After(*f.accessedBefore):
		problem = "accessed-after must not exceed accessed-before"
	case f.createdAfter != nil && f.createdBefore != nil && f.createdAfter.After(*f.createdBefore):
		problem = "created-after must not exceed created-before"
	case f.neverAccessed != nil && *f.neverAccessed && (f.accessedAfter != nil || f.accessedBefore != nil):
		problem = "never-accessed=true cannot be combined with access bounds"
	}
	return f, problem
}

// matches says whether a row passes. A row that was never read (accessedAt
// nil) passes no access bound.
func (f filter) matches(size int64, createdAt time.Time, accessedAt *time.Time) bool {
	return (f.minSize == nil || size >= *f.minSize) &&
		(f.maxSize == nil || size <= *f.maxSize) &&
		(f.createdAfter == nil || !createdAt.Before(*f.createdAfter)) &&
		(f.createdBefore == nil || !createdAt.After(*f.createdBefore)) &&
		(f.neverAccessed == nil || *f.neverAccessed == (accessedAt == nil)) &&
		(f.accessedAfter == nil || accessedAt != nil && !accessedAt.Before(*f.accessedAfter)) &&
		(f.accessedBefore == nil || accessedAt != nil && !accessedAt.After(*f.accessedBefore))
}
