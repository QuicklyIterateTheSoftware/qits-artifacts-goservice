package upstream

import (
	"context"
	"errors"
	"net/url"
	"strconv"
)

// The census of the old Java store (qits-3560): what it holds, one type at a
// time, in the spelling of the GC. The release (internal/backfill) and the
// GC (internal/gc) read it.
//
//	GET /artifacts/api/migration/census?type=<type>&limit=500&cursor=<cursor>

const (
	// CensusPath is the path of the census.
	CensusPath = "/artifacts/api/migration/census"
	// CensusLimit is the page size asked of the census (its maximum).
	CensusLimit = 500
	// censusBytes caps one census page. It is held in memory.
	censusBytes = 64 << 20
)

// CensusItem is one item of the census.
type CensusItem struct {
	Type       string       `json:"type"`
	Repository string       `json:"repository"`
	Identity   string       `json:"identity"`
	Blobs      []CensusBlob `json:"blobs"`
}

// CensusBlob is one blob of a census item.
type CensusBlob struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// CensusPage is one page of the census. NextCursor is nil or "" on the last.
type CensusPage struct {
	Items      []CensusItem `json:"items"`
	NextCursor *string      `json:"nextCursor"`
}

// Census reads one page of the census of type wire. cursor is "" for the
// first page.
func (c *Client) Census(ctx context.Context, wire, cursor string) (CensusPage, error) {
	path := CensusPath + "?type=" + url.QueryEscape(wire) + "&limit=" + strconv.Itoa(CensusLimit)
	if cursor != "" {
		path += "&cursor=" + url.QueryEscape(cursor)
	}
	var page CensusPage
	err := c.GetJSON(ctx, Service(), path, censusBytes, &page)
	return page, err
}

// ErrCursorLoop is a census that answered a cursor it answered before.
var ErrCursorLoop = errors.New("the Java census answered a cursor it answered before")
