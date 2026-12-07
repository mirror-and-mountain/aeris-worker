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
	dockerfile, err := DerivedDockerfile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"runtime", "development-tools", "setup", "ssh", "editor"} {
		if !strings.Contains(dockerfile, "FROM "+bundle.Manifest.Images[target]+" AS "+target+"\n") {
			t.Errorf("%s image not pinned", target)
		}
	}
	if strings.Count(dockerfile, "docker-php-serversideup-set-id") != 5 ||
		strings.Count(dockerfile, "--dir /home/www-data") != 4 ||
		!strings.Contains(dockerfile, "USER www-data\nFROM "+bundle.Manifest.Images["ssh"]) ||
		!strings.HasSuffix(dockerfile, "USER root\n") {
		t.Fatalf("incorrect ownership adaptation:\n%s", dockerfile)
	}
	bundle.Manifest.Images["runtime"] = "attacker\nRUN echo hacked"
	if _, err := DerivedDockerfile(bundle); err == nil {
		t.Fatal("invalid image accepted into Dockerfile")
	}
}
