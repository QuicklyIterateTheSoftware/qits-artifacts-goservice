package contracts_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/contracts/states"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/files"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

func init() {
	stRegister("the default caches", func() map[string]string {
		return map[string]string{"repository": "hub"}
	}, nil)

	stRegister("a mirror holding no cache roots", stNoParams, func(c *states.Context) error {
		_, err := c.Deps.DB.Exec(c.Ctx,
			`DELETE FROM repository WHERE type IN ('NPM_PROXY', 'MAVEN_PROXY', 'GO_PROXY', 'OCI_MIRROR', 'PYPI_PROXY', 'HUGGINGFACE_PROXY')`)
		return err
	})

	stRegister("a mirror fronting no registries", stNoParams, func(c *states.Context) error {
		_, err := c.Deps.DB.Exec(c.Ctx, `DELETE FROM oci_mirror_upstream`)
		return err
	})

	stRegister("no cache root of that name", func() map[string]string {
		return map[string]string{"repository": "contract-absent-root"}
	}, nil)

	stRegister("a maven cache holding a cached artifact", func() map[string]string {
		return map[string]string{"repository": "central"}
	}, func(c *states.Context) error {
		for _, item := range []struct {
			rel, file, ct, body string
		}{
			{"org/example/contract-library/1.0.0/contract-library-1.0.0.jar", "contract-library-1.0.0.jar", "application/java-archive", "jar-bytes"},
			{"org/example/contract-library/1.0.0/contract-library-1.0.0.pom", "contract-library-1.0.0.pom", "application/xml", "<project/>"},
		} {
			volPath := "maven/central/" + item.rel
			temp, err := c.Deps.Volume.Stage(c.Ctx, strings.NewReader(item.body), blobfs.WriteOptions{})
			if err != nil {
				return err
			}
			_, _, err = c.Deps.Files.Publish(c.Ctx, temp, files.New{
				Path:        volPath,
				Repository:  "central",
				ContentType: item.ct,
				Source:      files.SourceUpstream,
			}, nil)
			if err != nil {
				return err
			}
			if _, err := c.Deps.DB.Exec(c.Ctx, `
				INSERT INTO maven_file (path, repository, rel_path, group_id, artifact_id, version, file)
				VALUES ($1, 'central', $2, 'org.example', 'contract-library', '1.0.0', $3)`,
				volPath, item.rel, item.file); err != nil {
				return err
			}
		}
		return nil
	})

	stRegister("a maven cache holding cached metadata", func() map[string]string {
		return map[string]string{
			"artifact":   "contract-evicted",
			"groupPath":  "org/example",
			"name":       "org.example:contract-evicted",
			"path":       "org/example/contract-evicted/maven-metadata.xml",
			"repository": "central",
		}
	}, func(c *states.Context) error {
		metaPath := "org/example/contract-evicted/maven-metadata.xml"
		now := pgtype.Timestamptz{Time: c.Deps.Clock(), Valid: true}
		return c.Deps.Queries().MirrorUpsertMavenMetadata(c.Ctx, store.MirrorUpsertMavenMetadataParams{
			Repository: "central",
			Path:       metaPath,
			Doc:        "<metadata><groupId>org.example</groupId><artifactId>contract-evicted</artifactId></metadata>",
			FetchedAt:  now,
		})
	})

	stRegister("an npm cache holding a package", func() map[string]string {
		return map[string]string{"repository": "npmjs"}
	}, func(c *states.Context) error {
		tgzPath := "npm/npmjs/left-pad/-/left-pad-1.3.0.tgz"
		temp, err := c.Deps.Volume.Stage(c.Ctx, strings.NewReader("fake-tgz"), blobfs.WriteOptions{})
		if err != nil {
			return err
		}
		_, _, err = c.Deps.Files.Publish(c.Ctx, temp, files.New{
			Path:        tgzPath,
			Repository:  "npmjs",
			ContentType: "application/gzip",
			Source:      files.SourceUpstream,
		}, nil)
		if err != nil {
			return err
		}
		if _, err := c.Deps.DB.Exec(c.Ctx, `
			INSERT INTO npm_version (repository, package_name, version, tarball_path, integrity, shasum, manifest_json, created_at)
			VALUES ('npmjs', 'left-pad', '1.3.0', $1, 'sha512-fake', '0000000000000000000000000000000000000000', '{"name":"left-pad","version":"1.3.0"}', now())`,
			tgzPath); err != nil {
			return err
		}
		_, err = c.Deps.DB.Exec(c.Ctx, `
			INSERT INTO npm_dist_tag (repository, package_name, tag, version)
			VALUES ('npmjs', 'left-pad', 'latest', '1.3.0')`)
		return err
	})

	stRegister("a mirror holding a pinned and an unpinned tag", func() map[string]string {
		return map[string]string{"repository": "hub"}
	}, func(c *states.Context) error {
		aged := c.Deps.Clock().Add(-10 * 24 * time.Hour)
		layer24 := shaSum("node-24-alpine-layer")
		layer22 := shaSum("node-22-alpine-layer")
		cfg24 := shaSum("node-24-alpine-config")
		cfg22 := shaSum("node-22-alpine-config")
		man24 := shaSum("node-24-alpine-manifest")
		man22 := shaSum("node-22-alpine-manifest")

		for _, m := range []struct {
			tag, dgst, cfg, layer string
		}{
			{"24-alpine", man24, cfg24, layer24},
			{"22-alpine", man22, cfg22, layer22},
		} {
			if _, err := c.Deps.DB.Exec(c.Ctx, `
				INSERT INTO oci_manifest (repository, image, digest, media_type, size_bytes, image_bytes, created_at, pushed_at, source)
				VALUES ('hub', 'library/node', $1, 'application/vnd.oci.image.manifest.v1+json', 400, 622, $2, $2, 'upstream')`,
				m.dgst, aged); err != nil {
				return err
			}
			if _, err := c.Deps.DB.Exec(c.Ctx, `
				INSERT INTO oci_manifest_ref (repository, image, digest, position, kind, ref_digest, ref_size, media_type)
				VALUES
					('hub', 'library/node', $1, 0, 'config', $2, 100, 'application/vnd.oci.image.config.v1+json'),
					('hub', 'library/node', $1, 1, 'layer', $3, 122, 'application/vnd.oci.image.layer.v1.tar+gzip')`,
				m.dgst, m.cfg, m.layer); err != nil {
				return err
			}
			if _, err := c.Deps.DB.Exec(c.Ctx, `
				INSERT INTO oci_tag (repository, image, tag, digest, updated_at, source)
				VALUES ('hub', 'library/node', $1, $2, $3, 'upstream')`,
				m.tag, m.dgst, aged); err != nil {
				return err
			}
		}
		return nil
	})
}

func shaSum(s string) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s", s)))
	return "sha256:" + hex.EncodeToString(h[:])
}
