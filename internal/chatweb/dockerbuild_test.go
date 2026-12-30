package chatweb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The reason a failed build gives starts with the download error, not with Docker's excerpt of
// the Dockerfile.
func TestDockerBuildSaysWhatFailed(t *testing.T) {
	const cause = "E: Failed to fetch http://deb.debian.org/debian/dists/trixie/InRelease  Temporary failure resolving 'deb.debian.org'"
	bin := t.TempDir()
	script := "#!/bin/sh\ncat <<'EOF'\n#7 7.437 " + cause + "\n" + strings.Repeat("  92 |     RUN a line of the Dockerfile's excerpt\n", 20) + "EOF\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := DockerBuild(context.Background(), BuildSpec{Context: bin, Out: bin}, func(string) {})
	if err == nil || !strings.HasPrefix(err.Error(), "exit status 1: "+cause) || !strings.Contains(err.Error(), "Dockerfile's excerpt") {
		t.Fatalf("%v", err)
	}
}
