// Copyright Built On Envoy
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

//go:build integration

package oci

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"

	internaltesting "github.com/tetratelabs/built-on-envoy/internal/testing"
)

func init() {
	repoClientTests = append(repoClientTests, repoClientTest{
		name:          "docker registry",
		newRepoClient: newLocalRegistryRepositoryClient,
	})
}

func newLocalRegistryRepositoryClient(t *testing.T) RepositoryClient {
	// Create a remote repository and client
	logger := internaltesting.NewTLogger(t)
	repoRef := fmt.Sprintf("%s/test/extension", testRegistry.Address)
	repo, err := NewRemoteRepository(logger, repoRef, &ClientOptions{
		PlainHTTP: true, // Local registry doesn't use TLS
	})
	require.NoError(t, err)

	return NewRepositoryClient(logger, repo)
}

func TestPullMultiArch(t *testing.T) {
	logger := internaltesting.NewTLogger(t)
	builder := internaltesting.CreateBuildxBuilderForTest(t)

	// Create the multi-arch image
	testRepo := fmt.Sprintf("%s/test-multiarch", testRegistry.Address)
	// #nosec G204
	cmd := exec.CommandContext(t.Context(), "docker", "buildx", "build",
		"--builder", builder,
		"--platform", "linux/amd64,linux/arm64",
		"-t", testRepo+":latest",
		"--push",
		"testdata",
	)
	output, err := cmd.CombinedOutput()
	t.Logf("docker buildx output: %s", string(output))
	require.NoError(t, err)

	repo, err := NewRemoteRepository(logger, testRepo, &ClientOptions{PlainHTTP: true})
	require.NoError(t, err)
	client := NewRepositoryClient(logger, repo)

	tests := []struct {
		name     string
		platform *ocispec.Platform
		wantErr  error
	}{
		{
			name:     "linux/amd64",
			platform: &ocispec.Platform{OS: "linux", Architecture: "amd64"},
		},
		{
			name:     "linux/arm64",
			platform: &ocispec.Platform{OS: "linux", Architecture: "arm64"},
		},
		{
			name:     "darwin/arm64 (unsupported platform)",
			platform: &ocispec.Platform{OS: "darwin", Architecture: "arm64"},
			wantErr:  ErrPlatformNotFound,
		},
	}

	// Pull each multiarch image and verify that it only contains the expected file.
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dest := t.TempDir()

			manifest, _, err := client.Pull(t.Context(), "latest", dest, tc.platform)
			require.ErrorIs(t, err, tc.wantErr)
			if tc.wantErr != nil {
				return
			}

			require.NotNil(t, manifest)

			// Verify that only the expected file for the platform is present in the pulled directory.
			require.DirExists(t, dest+"/files")
			files, err := os.ReadDir(dest + "/files")
			require.NoError(t, err)
			require.Len(t, files, 1)
			require.Equal(t, fmt.Sprintf("test-%s-%s.txt",
				tc.platform.OS, tc.platform.Architecture), files[0].Name())
		})
	}
}

// TestPullOCIPushIndex covers the images that the release publishes for native extensions:
// single-platform images pushed with extensions/oci-push.sh (including darwin) and merged into a
// multi-platform index with `oras manifest index create`. It checks that Pull selects the image of
// each platform, and that the annotations can be read both from the platform manifests and, for
// platforms that are not published, from the index (used to fall back to the source artifact).
func TestPullOCIPushIndex(t *testing.T) {
	logger := internaltesting.NewTLogger(t)

	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	// #nosec G204 -- test-controlled command and args.
	orasPath, err := exec.CommandContext(t.Context(), "go", "tool", "-n",
		"-modfile="+filepath.Join(root, "tools", "go.mod"), "oras").Output()
	require.NoError(t, err)

	const annotation = "io.tetratelabs.built-on-envoy.extension.type=rust"
	testRepo := fmt.Sprintf("%s/test-oci-push", testRegistry.Address)
	pushScript := filepath.Join(root, "extensions", "oci-push.sh")
	env := append(os.Environ(),
		"ORAS="+strings.TrimSpace(string(orasPath)),
		"BOE_REGISTRY_INSECURE=true",
	)
	runPush := func(args ...string) {
		t.Helper()
		// #nosec G204 -- test-controlled command and args.
		cmd := exec.CommandContext(t.Context(), pushScript, args...)
		cmd.Env = env
		output, cmdErr := cmd.CombinedOutput()
		t.Logf("oci-push.sh %s: %s", strings.Join(args, " "), output)
		require.NoError(t, cmdErr)
	}

	platforms := []ocispec.Platform{
		{OS: "linux", Architecture: "amd64"},
		{OS: "linux", Architecture: "arm64"},
		{OS: "darwin", Architecture: "arm64"},
	}
	digests := t.TempDir()
	digestFiles := make([]string, 0, len(platforms))
	for _, p := range platforms {
		dist := t.TempDir()
		name := fmt.Sprintf("test-%s-%s.txt", p.OS, p.Architecture)
		require.NoError(t, os.WriteFile(filepath.Join(dist, name), []byte(name), 0o600))
		digestFile := filepath.Join(digests, p.OS+"-"+p.Architecture)
		runPush("platform", dist, p.OS, p.Architecture, testRepo, digestFile, "--annotation", annotation)
		digestFiles = append(digestFiles, digestFile)
	}
	runPush(append(append([]string{"index", testRepo, "1.0.0,dev"}, digestFiles...), "--annotation", annotation)...)

	repo, err := NewRemoteRepository(logger, testRepo, &ClientOptions{PlainHTTP: true})
	require.NoError(t, err)
	client := NewRepositoryClient(logger, repo)

	for _, tag := range []string{"1.0.0", "dev"} {
		for _, p := range platforms {
			t.Run(tag+"/"+p.OS+"/"+p.Architecture, func(t *testing.T) {
				dest := t.TempDir()
				manifest, _, err := client.Pull(t.Context(), tag, dest, &p)
				require.NoError(t, err)
				require.Equal(t, "rust", manifest.Annotations[ociAnnotationExtensionType])

				// The layer is extracted at the root of the destination, like a buildx image.
				files, err := os.ReadDir(dest)
				require.NoError(t, err)
				require.Len(t, files, 1)
				require.Equal(t, fmt.Sprintf("test-%s-%s.txt", p.OS, p.Architecture), files[0].Name())
			})
		}
	}

	t.Run("unsupported platform", func(t *testing.T) {
		manifest, err := client.FetchManifest(t.Context(), "1.0.0",
			&ocispec.Platform{OS: "darwin", Architecture: "amd64"})
		require.ErrorIs(t, err, ErrPlatformNotFound)
		require.NotNil(t, manifest)
		require.Equal(t, "rust", manifest.Annotations[ociAnnotationExtensionType])
	})
}
