// SPDX-License-Identifier: MPL-2.0
//go:build live

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestLiveSpotifyUpdate exercises the real CLI update path against Spotify's CDN.
// It is run separately from the regular unit tests because it needs network access.
func TestLiveSpotifyUpdate(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.soloistBinary()); !os.IsNotExist(err) {
		t.Fatalf("expected no installed Soloist before update; stat error: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	a := app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr}
	if code := a.run(ctx, []string{"update"}); code != 0 {
		t.Fatalf("soloistd update exited %d: %s%s", code, stdout.String(), stderr.String())
	}
	if !fileIsExecutable(p.soloistBinary()) {
		t.Fatal("update did not install an executable Soloist binary")
	}
	metadata, err := loadReleaseMetadata(p)
	if err != nil {
		t.Fatalf("read installed release metadata: %v", err)
	}
	archive, err := archiveName(runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Archive != archive {
		t.Fatalf("installed release metadata does not identify the current archive: %+v", metadata)
	}

	out, err := exec.CommandContext(ctx, p.soloistBinary(), "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("run downloaded Soloist: %v: %s", err, out)
	}
	if !strings.HasPrefix(string(out), "soloist ") {
		t.Fatalf("unexpected Soloist version output: %q", out)
	}
	updated, err := a.checkForUpdate(ctx, p)
	if err != nil {
		t.Fatalf("check latest Spotify release: %v", err)
	}
	if updated {
		t.Fatal("freshly downloaded Soloist did not match the latest Spotify release")
	}
	t.Logf("installed %s; %s", strings.TrimSpace(string(out)), metadata.ETag)
}
