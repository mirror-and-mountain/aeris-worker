package runtimerelease

import (
	"bytes"
	"strings"
	"testing"
)

func TestDerivedDockerfilePinsEveryPublishedImage(t *testing.T) {
	bundle, err := ReadArchive(bytes.NewReader(testReleaseArchive(t, nil)), "v1.2.3-beta.1")
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, err := DerivedDockerfile(bundle, "meros")
	if err != nil {
		t.Fatal(err)
	}
	images := map[string]string{
		"runtime": bundle.Manifest.Applications["meros"].Runtime,
		"setup":   bundle.Manifest.Applications["meros"].Setup,
	}
	for _, role := range SharedImages {
		images[role] = bundle.Manifest.Images[role]
	}
	for target, image := range images {
		if !strings.Contains(image, "@sha256:") || !strings.Contains(dockerfile, "FROM "+image+" AS "+target+"\n") {
			t.Errorf("%s image not pinned", target)
		}
	}
	if !strings.Contains(images["runtime"], "aeris-worker-meros-runtime@") {
		t.Fatalf("runtime image is not app specific: %s", images["runtime"])
	}
	if _, err := DerivedDockerfile(bundle, "unknown"); err == nil {
		t.Fatal("Dockerfile derived for an app outside the release")
	}
	if strings.Count(dockerfile, "docker-php-serversideup-set-id") != 5 ||
		strings.Count(dockerfile, "--dir /home/www-data") != 4 ||
		!strings.Contains(dockerfile, "USER www-data\nFROM "+bundle.Manifest.Images["ssh"]) ||
		!strings.HasSuffix(dockerfile, "USER root\n") {
		t.Fatalf("incorrect ownership adaptation:\n%s", dockerfile)
	}
	bundle.Manifest.Applications["meros"] = ApplicationImages{Runtime: "attacker\nRUN echo hacked", Setup: images["setup"]}
	if _, err := DerivedDockerfile(bundle, "meros"); err == nil {
		t.Fatal("invalid image accepted into Dockerfile")
	}
}
