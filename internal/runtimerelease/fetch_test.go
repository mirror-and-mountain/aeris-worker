package runtimerelease

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

type imageRunner struct {
	archive    []byte
	repoDigest string
	args       [][]string
	err        error
}

func (runner *imageRunner) RunSplit(_ context.Context, _ string, args, _ []string, stdout, _ io.Writer) error {
	runner.args = append(runner.args, append([]string(nil), args...))
	if runner.err != nil {
		return runner.err
	}
	if args[0] == "image" && args[1] == "inspect" {
		_, err := io.WriteString(stdout, runner.repoDigest)
		return err
	}
	if args[0] == "image" && args[1] == "save" {
		_, err := stdout.Write(runner.archive)
		return err
	}
	return nil
}

func TestResolvePinsVersionBeforeReadingRelease(t *testing.T) {
	reference := releaseImagePrefix + "sha256:" + strings.Repeat("a", 64)
	runner := &imageRunner{archive: testReleaseArchive(t, nil), repoDigest: `["` + reference + `"]`}
	got, bundle, err := Resolve(context.Background(), runner, "docker", "v1.2.3-beta.1", nil)
	if err != nil || got != reference || bundle.Manifest.Version != "v1.2.3-beta.1" {
		t.Fatalf("resolve: %s %v", got, err)
	}
	tag := releaseRepository + ":1.2.3-beta.1"
	expected := [][]string{{"pull", tag}, {"image", "inspect", "--format", "{{json .RepoDigests}}", tag},
		{"pull", reference}, {"image", "save", reference}}
	if !reflect.DeepEqual(runner.args, expected) {
		t.Fatalf("unexpected commands: %v", runner.args)
	}
	for _, invalid := range []string{
		"not-json",
		`["ghcr.io/foreign/image@sha256:` + strings.Repeat("a", 64) + `"]`,
		`["` + reference + `","` + releaseImagePrefix + `sha256:` + strings.Repeat("b", 64) + `"]`,
	} {
		runner.repoDigest, runner.args = invalid, nil
		if _, _, err := Resolve(context.Background(), runner, "docker", "v1.2.3-beta.1", nil); err == nil || len(runner.args) != 2 {
			t.Fatalf("invalid digest response accepted: %s", invalid)
		}
	}
}

func TestFetchPullsOnlyPinnedReleaseAndValidatesArchive(t *testing.T) {
	reference := releaseImagePrefix + "sha256:" + strings.Repeat("a", 64)
	runner := &imageRunner{archive: testReleaseArchive(t, nil)}
	bundle, err := Fetch(context.Background(), runner, "docker", reference, "v1.2.3-beta.1", nil)
	if err != nil || bundle.Manifest.Version != "v1.2.3-beta.1" {
		t.Fatalf("fetch failed: %v", err)
	}
	expected := [][]string{{"pull", reference}, {"image", "save", reference}}
	if !reflect.DeepEqual(runner.args, expected) {
		t.Fatalf("unexpected commands: %v", runner.args)
	}
	for _, invalid := range []string{
		"ghcr.io/mirror-and-mountain/aeris-worker-release:latest",
		"ghcr.io/other/aeris-worker-release@sha256:" + strings.Repeat("a", 64),
		reference + "x",
	} {
		runner.args = nil
		if _, err := Fetch(context.Background(), runner, "docker", invalid, "v1.2.3-beta.1", nil); err == nil || len(runner.args) != 0 {
			t.Fatalf("invalid reference reached engine: %s", invalid)
		}
	}
	runner.args = nil
	if _, err := Fetch(context.Background(), runner, "docker", reference, "bad", nil); err == nil || len(runner.args) != 0 {
		t.Fatal("invalid version reached engine")
	}
}

func TestFetchSurfacesEngineAndArchiveFailures(t *testing.T) {
	reference := releaseImagePrefix + "sha256:" + strings.Repeat("a", 64)
	runner := &imageRunner{err: errors.New("engine failed")}
	if _, err := Fetch(context.Background(), runner, "podman", reference, "v1.2.3-beta.1", nil); err == nil {
		t.Fatal("engine failure ignored")
	}
	runner.err = nil
	runner.archive = []byte("not an archive")
	if _, err := Fetch(context.Background(), runner, "podman", reference, "v1.2.3-beta.1", nil); err == nil {
		t.Fatal("invalid archive accepted")
	}
	runner.archive = make([]byte, maxArchiveSize+1)
	if _, err := Fetch(context.Background(), runner, "docker", reference, "v1.2.3-beta.1", nil); err == nil {
		t.Fatal("oversized archive accepted")
	}
}
