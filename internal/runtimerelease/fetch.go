package runtimerelease

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const releaseImagePrefix = imagePrefix + "release@"
const releaseRepository = imagePrefix + "release"

// ErrInvalidRelease indicates that a release reference or version is invalid.
var ErrInvalidRelease = errors.New("invalid runtime release request")

// Runner runs an engine command with separately captured output and diagnostics.
type Runner interface {
	RunSplit(context.Context, string, []string, []string, io.Writer, io.Writer) error
}

// Resolve finds the immutable release digest behind a published version tag.
func Resolve(ctx context.Context, runner Runner, engine, version string, environment []string) (string, Bundle, error) {
	if runner == nil || (engine != "docker" && engine != "podman") ||
		len(version) > 128 || !versionPattern.MatchString(version) {
		return "", Bundle{}, ErrInvalidRelease
	}
	tag, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), "+")
	tagged := releaseRepository + ":" + tag
	if err := runner.RunSplit(ctx, engine, []string{"pull", tagged}, environment, io.Discard, io.Discard); err != nil {
		return "", Bundle{}, fmt.Errorf("pull runtime release version: %w", err)
	}
	var output archiveOutput
	if err := runner.RunSplit(ctx, engine, []string{"image", "inspect", "--format", "{{json .RepoDigests}}", tagged}, environment, &output, io.Discard); err != nil {
		return "", Bundle{}, fmt.Errorf("inspect runtime release digest: %w", err)
	}
	if output.buffer.Len() > 16384 {
		return "", Bundle{}, errors.New("runtime release digest response exceeds size limit")
	}
	var digests []string
	if err := json.Unmarshal(output.buffer.Bytes(), &digests); err != nil {
		return "", Bundle{}, errors.New("container engine returned invalid release digests")
	}
	reference := ""
	for _, digest := range digests {
		if !validReference(digest, version) {
			continue
		}
		if reference != "" && reference != digest {
			return "", Bundle{}, errors.New("container engine returned ambiguous release digests")
		}
		reference = digest
	}
	if reference == "" {
		return "", Bundle{}, errors.New("container engine did not report an immutable release digest")
	}
	bundle, err := Fetch(ctx, runner, engine, reference, version, environment)
	if err != nil {
		return "", Bundle{}, err
	}
	return reference, bundle, nil
}

// Fetch pulls and inspects a digest-pinned release image without executing it.
func Fetch(ctx context.Context, runner Runner, engine, reference, version string, environment []string) (Bundle, error) {
	if runner == nil || (engine != "docker" && engine != "podman") ||
		!validReference(reference, version) {
		return Bundle{}, ErrInvalidRelease
	}
	if err := runner.RunSplit(ctx, engine, []string{"pull", reference}, environment, io.Discard, io.Discard); err != nil {
		return Bundle{}, fmt.Errorf("pull immutable runtime release: %w", err)
	}
	output := &archiveOutput{}
	if err := runner.RunSplit(ctx, engine, []string{"image", "save", reference}, environment, output, io.Discard); err != nil {
		return Bundle{}, fmt.Errorf("export immutable runtime release: %w", err)
	}
	bundle, err := ReadArchive(bytes.NewReader(output.buffer.Bytes()), version)
	if err != nil {
		return Bundle{}, fmt.Errorf("validate immutable runtime release: %w", err)
	}
	return bundle, nil
}

func validReference(reference, version string) bool {
	return strings.HasPrefix(reference, releaseImagePrefix) &&
		digestPattern.MatchString(strings.TrimPrefix(reference, releaseImagePrefix)) &&
		len(version) <= 128 && versionPattern.MatchString(version)
}

type archiveOutput struct {
	buffer bytes.Buffer
}

func (output *archiveOutput) Write(data []byte) (int, error) {
	if len(data) > maxArchiveSize-output.buffer.Len() {
		return 0, errors.New("runtime archive exceeds size limit")
	}
	return output.buffer.Write(data)
}
