package explorer

import (
	"context"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/oci"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// imageJSON is the Java ImageSummary. SizeBytes is every blob the image's
// manifests reach, each digest once.
type imageJSON = apigen.ImageSummary

// tagJSON is the Java ImageTagSummary. CreatedAt is when the tag last came
// to name its digest. SizeBytes is the footprint of that manifest.
type tagJSON = apigen.ImageTagSummary

// manifestJSON is the Java ImageManifestSummary.
type manifestJSON = apigen.ImageManifestSummary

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

// ListImages is: the images of an OCI repository, by name.
func (h *handlers) ListImages(ctx context.Context, call apigen.ListImagesCall) (none apigen.ListImagesAnswer, _ error) {
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.OCIImages)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListImages404(refused.why), nil
	case refused != nil:
		return apigen.ListImages400(refused.why), nil
	}
	list, err := h.listImages(ctx, repo)
	if err != nil {
		return none, &app.Failure{What: "listing the images of " + repo, Err: err}
	}
	return apigen.ListImages200(apigen.ListImagesResponse{Images: list}), nil
}

func (h *handlers) listImages(ctx context.Context, repo string) ([]imageJSON, error) {
	g, err := oci.For(h.d)
	if err != nil {
		return nil, err
	}
	rows, err := g.Images(ctx, repo)
	if err != nil {
		return nil, err
	}
	list := make([]imageJSON, 0, len(rows))
	for _, i := range rows {
		list = append(list, imageJSON{Name: i.Name, TagCount: i.TagCount, ManifestCount: i.ManifestCount, SizeBytes: i.SizeBytes})
	}
	return list, nil
}

// ListImageTagSummaries is: the tags of one image, ascending.
func (h *handlers) ListImageTagSummaries(ctx context.Context, call apigen.ListImageTagSummariesCall) (none apigen.ListImageTagSummariesAnswer, _ error) {
	image := call.Image()
	f, problem := parseFilter(call)
	if problem != "" {
		return apigen.ListImageTagSummaries400(apigen.Message{Message: problem}), nil
	}
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.OCIImages)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListImageTagSummaries404(refused.why), nil
	case refused != nil:
		return apigen.ListImageTagSummaries400(refused.why), nil
	}
	list, err := h.listTags(ctx, repo, image, f)
	if err != nil {
		return none, &app.Failure{What: "listing the tags of " + repo + "/" + image, Err: err}
	}
	return apigen.ListImageTagSummaries200(apigen.ListTagsResponse{Tags: list}), nil
}

func (h *handlers) listTags(ctx context.Context, repo, image string, f filter) ([]tagJSON, error) {
	g, err := oci.For(h.d)
	if err != nil {
		return nil, err
	}
	rows, err := g.Tags(ctx, repo, image)
	if err != nil {
		return nil, err
	}
	list := make([]tagJSON, 0, len(rows))
	for _, t := range rows {
		if f.matches(t.SizeBytes, t.UpdatedAt, t.AccessedAt) {
			list = append(list, tagOf(t))
		}
	}
	return list, nil
}

// ListImageManifestSummaries is: the manifests of one image by
// digest, tagged or not.
func (h *handlers) ListImageManifestSummaries(ctx context.Context, call apigen.ListImageManifestSummariesCall) (none apigen.ListImageManifestSummariesAnswer, _ error) {
	image := call.Image()
	f, problem := parseFilter(call)
	if problem != "" {
		return apigen.ListImageManifestSummaries400(apigen.Message{Message: problem}), nil
	}
	repo, refused, err := h.repository(ctx, call.Repo(), repositories.OCIImages)
	switch {
	case err != nil:
		return none, err
	case refused != nil && refused.missing:
		return apigen.ListImageManifestSummaries404(refused.why), nil
	case refused != nil:
		return apigen.ListImageManifestSummaries400(refused.why), nil
	}
	list, err := h.listManifests(ctx, repo, image, f)
	if err != nil {
		return none, &app.Failure{What: "listing the manifests of " + repo + "/" + image, Err: err}
	}
	return apigen.ListImageManifestSummaries200(apigen.ListManifestsResponse{Manifests: list}), nil
}

func (h *handlers) listManifests(ctx context.Context, repo, image string, f filter) ([]manifestJSON, error) {
	g, err := oci.For(h.d)
	if err != nil {
		return nil, err
	}
	rows, err := g.Manifests(ctx, repo, image)
	if err != nil {
		return nil, err
	}
	list := make([]manifestJSON, 0, len(rows))
	for _, m := range rows {
		if f.matches(m.SizeBytes, m.CreatedAt, m.AccessedAt) {
			list = append(list, manifestOf(m))
		}
	}
	return list, nil
}
