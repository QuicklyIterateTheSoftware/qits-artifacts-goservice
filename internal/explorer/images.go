package explorer

import (
	"net/http"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// imageJSON is the Java ImageSummary. SizeBytes is every blob the image's
// manifests reach, each digest once.
type imageJSON struct {
	Name          string `json:"name"`
	TagCount      int64  `json:"tagCount"`
	ManifestCount int64  `json:"manifestCount"`
	SizeBytes     int64  `json:"sizeBytes"`
}

// tagJSON is the Java ImageTagSummary. CreatedAt is when the tag last came
// to name its digest. SizeBytes is the footprint of that manifest.
type tagJSON struct {
	Tag        string   `json:"tag"`
	Digest     string   `json:"digest"`
	SizeBytes  int64    `json:"sizeBytes"`
	CreatedAt  instant  `json:"createdAt"`
	AccessedAt *instant `json:"accessedAt"`
}

// manifestJSON is the Java ImageManifestSummary.
type manifestJSON struct {
	Digest     string   `json:"digest"`
	MediaType  string   `json:"mediaType"`
	SizeBytes  int64    `json:"sizeBytes"`
	CreatedAt  instant  `json:"createdAt"`
	AccessedAt *instant `json:"accessedAt"`
	Tags       []string `json:"tags"`
}

func tagOf(t oci.Tag) tagJSON {
	return tagJSON{Tag: t.Tag, Digest: t.Digest, SizeBytes: t.SizeBytes, CreatedAt: at(t.UpdatedAt), AccessedAt: optional(t.AccessedAt)}
}

func manifestOf(m oci.Manifest) manifestJSON {
	tags := m.Tags
	if tags == nil {
		tags = []string{}
	}
	return manifestJSON{Digest: m.Digest, MediaType: m.MediaType, SizeBytes: m.SizeBytes, CreatedAt: at(m.CreatedAt), AccessedAt: optional(m.AccessedAt), Tags: tags}
}

// images is listImages: the images of an OCI repository, by name.
func (h *handlers) images(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.repository(w, r, repositories.OCIImages)
	if !ok {
		return
	}
	list, err := h.listImages(w, r, repo)
	h.finish(w, "listing the images of "+repo, map[string]any{"images": list}, err)
}

func (h *handlers) listImages(w http.ResponseWriter, r *http.Request, repo string) ([]imageJSON, error) {
	g, err := oci.For(h.d)
	if err != nil {
		return nil, err
	}
	rows, err := g.Images(r.Context(), repo)
	if err != nil {
		return nil, err
	}
	list := make([]imageJSON, 0, len(rows))
	for _, i := range rows {
		list = append(list, imageJSON{Name: i.Name, TagCount: i.TagCount, ManifestCount: i.ManifestCount, SizeBytes: i.SizeBytes})
	}
	if h.d.Upstream.Enabled() { // upstream
		return h.unionImages(w, r, g, repo, list)
	}
	return list, nil
}

// tags is listImageTagSummaries: the tags of one image, ascending.
func (h *handlers) tags(w http.ResponseWriter, r *http.Request, image string) {
	f, problem := parseFilter(r.URL.Query())
	if problem != "" {
		httpkit.Message(w, http.StatusBadRequest, problem)
		return
	}
	repo, ok := h.repository(w, r, repositories.OCIImages)
	if !ok {
		return
	}
	list, err := h.listTags(w, r, repo, image)
	kept := make([]tagJSON, 0, len(list))
	for _, t := range list {
		if f.matches(t.SizeBytes, t.CreatedAt.Time, t.AccessedAt) {
			kept = append(kept, t)
		}
	}
	h.finish(w, "listing the tags of "+repo+"/"+image, map[string]any{"tags": kept}, err)
}

func (h *handlers) listTags(w http.ResponseWriter, r *http.Request, repo, image string) ([]tagJSON, error) {
	g, err := oci.For(h.d)
	if err != nil {
		return nil, err
	}
	rows, err := g.Tags(r.Context(), repo, image)
	if err != nil {
		return nil, err
	}
	if h.d.Upstream.Enabled() { // upstream
		return h.unionTags(w, r, rows)
	}
	list := make([]tagJSON, 0, len(rows))
	for _, t := range rows {
		list = append(list, tagOf(t))
	}
	return list, nil
}

// manifests is listImageManifestSummaries: the manifests of one image by
// digest, tagged or not.
func (h *handlers) manifests(w http.ResponseWriter, r *http.Request, image string) {
	f, problem := parseFilter(r.URL.Query())
	if problem != "" {
		httpkit.Message(w, http.StatusBadRequest, problem)
		return
	}
	repo, ok := h.repository(w, r, repositories.OCIImages)
	if !ok {
		return
	}
	list, err := h.listManifests(w, r, repo, image)
	kept := make([]manifestJSON, 0, len(list))
	for _, m := range list {
		if f.matches(m.SizeBytes, m.CreatedAt.Time, m.AccessedAt) {
			kept = append(kept, m)
		}
	}
	h.finish(w, "listing the manifests of "+repo+"/"+image, map[string]any{"manifests": kept}, err)
}

func (h *handlers) listManifests(w http.ResponseWriter, r *http.Request, repo, image string) ([]manifestJSON, error) {
	g, err := oci.For(h.d)
	if err != nil {
		return nil, err
	}
	rows, err := g.Manifests(r.Context(), repo, image)
	if err != nil {
		return nil, err
	}
	if h.d.Upstream.Enabled() { // upstream
		return h.unionManifests(w, r, rows)
	}
	list := make([]manifestJSON, 0, len(rows))
	for _, m := range rows {
		list = append(list, manifestOf(m))
	}
	return list, nil
}
