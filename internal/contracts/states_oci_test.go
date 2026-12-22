package contracts_test

import (
	"strconv"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
)

// The image states. An image is pushed as a client pushes it: the config
// and the layer with one POST each, then the manifest that names both.

const (
	stImage       = "contract-image"
	stAbsentImage = "contract-absent-image"
	stImageTag    = "2100.1.0"

	// The media type of the pushed manifest.
	fxOciManifestType = "application/vnd.oci.image.manifest.v1+json"

	// What the one layer of the image holds in contract.txt.
	fxImageContent = "a contract image\n"
	// The build that the untagged-manifest state pushes first.
	fxSupersededImageContent = "a superseded contract image\n"

	// The Go runner image of the runner-image state (qits-4786): qits-system
	// asks this tag list before it accepts a target's runner image pin.
	stRunnerImage        = "qits-system-runner-go"
	stRunnerImageTag     = "2026.1222.203357"
	fxRunnerImageContent = "a contract runner image\n"
)

// fxImage is the three parts of a single-architecture image.
type fxImage struct {
	Config, Layer, Manifest []byte
}

// fxBuildImage builds the image whose one layer holds content in
// contract.txt. The layer is a stored gzip of a fixed tar, so the digest of
// the manifest is the same on every machine.
func fxBuildImage(content string) fxImage {
	layerTar := fxTarText(map[string]string{"contract.txt": content})
	layer := fxStoredGzip(layerTar)
	config := []byte("{\"architecture\":\"amd64\",\"os\":\"linux\",\"config\":{}," +
		"\"rootfs\":{\"type\":\"layers\",\"diff_ids\":[\"sha256:" + fxSHA256(layerTar) +
		"\"]}}")
	manifest := "{\"schemaVersion\":2,\"mediaType\":\"" + fxOciManifestType + "\"," +
		"\"config\":{\"mediaType\":\"application/vnd.oci.image.config.v1+json\"," +
		"\"digest\":\"sha256:" + fxSHA256(config) + "\",\"size\":" + strconv.Itoa(len(config)) + "}," +
		"\"layers\":[{\"mediaType\":\"application/vnd.oci.image.layer.v1.tar+gzip\"," +
		"\"digest\":\"sha256:" + fxSHA256(layer) + "\",\"size\":" + strconv.Itoa(len(layer)) + "}]}"
	return fxImage{Config: config, Layer: layer, Manifest: []byte(manifest)}
}

func init() {
	stRegister("an image pushed under a tag", func() map[string]string { return stImageParams(stImage) }, stContractImage)
	stRegister("no image with the given name", func() map[string]string { return stImageParams(stAbsentImage) }, nil)
	stRegister("an image with a manifest no tag names", func() map[string]string {
		return map[string]string{"image": stImage, "imagesRepository": stRepoImages}
	}, func(c *states.Context) error {
		// The second push moves the tag. The first manifest stays stored,
		// and no tag names it.
		if err := stPushImage(c, fxSupersededImageContent); err != nil {
			return err
		}
		return stPushImage(c, fxImageContent)
	})
	// qits-4786: the consumer pact of qits-system, which refuses a runner
	// image pin to a tag the registry does not hold.
	stRegister("the image qits/qits-system-runner-go has the tag 2026.1222.203357", func() map[string]string {
		return map[string]string{"image": stRunnerImage, "imagesRepository": stRepoImages, "tag": stRunnerImageTag}
	}, func(c *states.Context) error {
		return stPushImageAs(c, stRunnerImage, stRunnerImageTag, fxRunnerImageContent)
	})
}

func stImageParams(image string) map[string]string {
	return map[string]string{"name": stRepoImages + "/" + image, "tag": stImageTag}
}

// stPushImage pushes contract-image under its tag with the given content.
func stPushImage(c *states.Context, content string) error {
	return stPushImageAs(c, stImage, stImageTag, content)
}

// stPushImageAs pushes an image of the images repository under a tag, with
// the given content.
func stPushImageAs(c *states.Context, imageName, tag, content string) error {
	name := stRepoImages + "/" + imageName
	image := fxBuildImage(content)
	for _, blob := range [][]byte{image.Config, image.Layer} {
		if err := stExpect(c, states.Request{
			Method:      "POST",
			Path:        "/v2/" + name + "/blobs/uploads/?digest=sha256:" + fxSHA256(blob),
			ContentType: "application/octet-stream",
			Body:        blob,
		}, 201); err != nil {
			return err
		}
	}
	return stExpect(c, states.Request{
		Method:      "PUT",
		Path:        "/v2/" + name + "/manifests/" + tag,
		ContentType: fxOciManifestType,
		Body:        image.Manifest,
	}, 201)
}

// stContractImage pushes the image of the image states.
func stContractImage(c *states.Context) error {
	return stPushImage(c, fxImageContent)
}
