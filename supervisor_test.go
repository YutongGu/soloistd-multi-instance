// SPDX-License-Identifier: MPL-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunDaemonRefreshesExitTenAndRestarts(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Soloist is Linux-only")
	}
	archive, err := archiveName(runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	newBinary := []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'soloist test build'; exit 0; fi\nexit 0\n")
	downloadBody := makeArchive(t, newBinary)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+archive {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodHead {
			http.Error(w, "metadata temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(downloadBody)
	}))
	defer server.Close()
	oldURL := downloadBaseURL
	downloadBaseURL = server.URL + "/"
	defer func() { downloadBaseURL = oldURL }()

	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(p, config{DeviceName: "Test device", APIKey: "secret"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p.soloistBinary()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.soloistBinary(), []byte("#!/bin/sh\nexit 10\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	a := app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr}
	if err := a.runDaemon(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr.String(), "exit 10") {
		t.Fatalf("stderr %q does not report expiry", stderr.String())
	}
	installed, err := os.ReadFile(p.soloistBinary())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(installed, newBinary) {
		t.Fatal("managed executable was not replaced by downloaded build")
	}
}

func TestCheckForUpdateDownloadsOnlyChangedRelease(t *testing.T) {
	archive, err := archiveName(runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	newBinary := []byte("#!/bin/sh\necho 'soloist proactive build'\n")
	downloadBody := makeArchive(t, newBinary)
	getCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+archive {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", `"v2"`)
		if r.Method == http.MethodGet {
			getCount++
			_, _ = w.Write(downloadBody)
		}
	}))
	defer server.Close()
	oldURL := downloadBaseURL
	downloadBaseURL = server.URL + "/"
	defer func() { downloadBaseURL = oldURL }()

	p := testPaths(t)
	if err := os.MkdirAll(filepath.Dir(p.soloistBinary()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.soloistBinary(), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := saveReleaseMetadata(p, releaseMetadata{Archive: archive, ETag: `"v1"`}); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	a := app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &bytes.Buffer{}}
	updated, err := a.checkForUpdate(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if !updated || getCount != 1 {
		t.Fatalf("first check: updated=%v GETs=%d, want true and 1", updated, getCount)
	}
	updated, err = a.checkForUpdate(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if updated || getCount != 1 {
		t.Fatalf("second check: updated=%v GETs=%d, want false and 1", updated, getCount)
	}
}

func TestRunDaemonPeriodicallyUpdatesAndRestarts(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Soloist is Linux-only")
	}
	archive, err := archiveName(runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	newBinary := []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'soloist periodic build'; exit 0; fi\nif [ \"$1\" = \"ctl\" ]; then echo '{\"type\":\"playback_state\",\"status\":\"paused\"}'; exit 0; fi\necho 'new build ran'\nexit 0\n")
	downloadBody := makeArchive(t, newBinary)
	headCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+archive {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodHead {
			headCount++
			if headCount == 1 {
				w.Header().Set("ETag", `"v1"`)
			} else {
				w.Header().Set("ETag", `"v2"`)
			}
			return
		}
		w.Header().Set("ETag", `"v2"`)
		_, _ = w.Write(downloadBody)
	}))
	defer server.Close()
	oldURL := downloadBaseURL
	oldInterval := updateCheckInterval
	downloadBaseURL = server.URL + "/"
	updateCheckInterval = 20 * time.Millisecond
	defer func() {
		downloadBaseURL = oldURL
		updateCheckInterval = oldInterval
	}()

	p := testPaths(t)
	if err := saveConfig(p, config{DeviceName: "Test device", APIKey: "secret"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p.soloistBinary()), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBinary := []byte("#!/bin/sh\ntrap 'exit 0' TERM\nwhile :; do sleep 0.01; done\n")
	if err := os.WriteFile(p.soloistBinary(), oldBinary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := saveReleaseMetadata(p, releaseMetadata{Archive: archive, ETag: `"v1"`}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	a := app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr}
	if err := a.runDaemon(ctx, nil); err != nil {
		t.Fatal(err)
	}
	logData, err := os.ReadFile(filepath.Join(p.managerLogs, "default.log"))
	if err != nil || !strings.Contains(stdout.String(), "Restarting Soloist with the new build") || !strings.Contains(string(logData), "new build ran") {
		t.Fatalf("update restart not logged: stdout=%q instance log=%q err=%v stderr=%q", stdout.String(), logData, err, stderr.String())
	}
}

func TestUpdateRestartWaitsForEachInstance(t *testing.T) {
	type pollControl struct {
		ticks   chan time.Time
		started chan struct{}
		stopped chan struct{}
	}
	newPollControl := func() pollControl {
		return pollControl{make(chan time.Time), make(chan struct{}), make(chan struct{})}
	}
	secondPoll, thirdPoll := newPollControl(), newPollControl()
	// The third instance starts only after the second has restarted and stopped polling.
	polls := make(chan pollControl, 2)
	polls <- secondPoll
	polls <- thirdPoll
	oldStartRestartPoll := startRestartPoll
	startRestartPoll = func() (<-chan time.Time, func()) {
		select {
		case poll := <-polls:
			close(poll.started)
			return poll.ticks, func() { close(poll.stopped) }
		default:
			panic("unexpected restart poll")
		}
	}
	defer func() { startRestartPoll = oldStartRestartPoll }()
	binary := filepath.Join(t.TempDir(), "soloist")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ntrap 'exit 0' TERM\nwhile :; do sleep 0.02; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		name    string
		updated bool
		err     error
	}
	results := make(chan result, 2)
	logs := t.TempDir()
	start := func(name string, idle *atomic.Bool, updates, restarts <-chan struct{}) {
		go func() {
			_, err, updated := (app{stdout: &bytes.Buffer{}}).runSoloistOnce(ctx, binary, nil, filepath.Join(logs, name+".log"), updates, restarts, func(context.Context) bool { return idle.Load() }, nil)
			results <- result{name, updated, err}
		}()
	}
	var firstIdle, secondIdle atomic.Bool
	firstIdle.Store(true)
	firstUpdates, secondUpdates := make(chan struct{}, 1), make(chan struct{}, 1)
	start("first", &firstIdle, firstUpdates, nil)
	start("second", &secondIdle, secondUpdates, nil)
	firstUpdates <- struct{}{}
	secondUpdates <- struct{}{}
	select {
	case got := <-results:
		if got.name != "first" || !got.updated || got.err != nil {
			t.Fatalf("first restart = %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("idle instance did not restart")
	}
	select {
	case <-secondPoll.started:
	case <-ctx.Done():
		t.Fatal("playing instance did not begin polling")
	}
	select {
	case got := <-results:
		t.Fatalf("playing instance restarted: %+v", got)
	default:
	}
	secondIdle.Store(true)
	select {
	case secondPoll.ticks <- time.Now():
	case <-ctx.Done():
		t.Fatal("playing instance did not accept a poll tick")
	}
	select {
	case got := <-results:
		if got.name != "second" || !got.updated || got.err != nil {
			t.Fatalf("second restart = %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("second instance did not restart after becoming idle")
	}
	select {
	case <-secondPoll.stopped:
	case <-ctx.Done():
		t.Fatal("poll was not stopped after restart")
	}
	var thirdIdle atomic.Bool
	thirdUpdates, thirdRestarts := make(chan struct{}, 1), make(chan struct{}, 1)
	start("third", &thirdIdle, thirdUpdates, thirdRestarts)
	thirdUpdates <- struct{}{}
	select {
	case <-thirdPoll.started:
	case <-ctx.Done():
		t.Fatal("third instance did not begin polling")
	}
	thirdRestarts <- struct{}{}
	select {
	case got := <-results:
		if got.name != "third" || !got.updated || got.err != nil {
			t.Fatalf("immediate restart = %+v", got)
		}
	case <-ctx.Done():
		t.Fatal("explicit restart did not override deferred update")
	}
	select {
	case <-thirdPoll.stopped:
	case <-ctx.Done():
		t.Fatal("poll was not stopped after explicit restart")
	}
}

func TestPlaybackIdleRequiresKnownIdleState(t *testing.T) {
	p := testPaths(t)
	if err := os.MkdirAll(filepath.Dir(p.soloistBinary()), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, response string
		want           bool
	}{
		{"playing", `{"type":"playback_state","status":"playing"}`, false},
		{"paused", `{"type":"playback_state","status":"paused"}`, true},
		{"idle", `{"type":"playback_state","status":"idle"}`, true},
		{"other event", `{"type":"error","status":"paused"}`, false},
		{"invalid", `not json`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			script := "#!/bin/sh\n[ \"$1 $2 $3 $4\" = \"ctl now --json --data-dir\" ] || exit 1\nprintf '%s\\n' '" + tt.response + "'\n"
			if err := os.WriteFile(p.soloistBinary(), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			if got := (app{}).playbackIdle(context.Background(), p, config{}); got != tt.want {
				t.Fatalf("playbackIdle = %v, want %v", got, tt.want)
			}
		})
	}
	t.Run("nonzero exit", func(t *testing.T) {
		script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"playback_state\",\"status\":\"paused\"}'\nexit 2\n"
		if err := os.WriteFile(p.soloistBinary(), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if (app{}).playbackIdle(context.Background(), p, config{}) {
			t.Fatal("nonzero ctl exit was treated as idle")
		}
	})
	t.Run("timeout", func(t *testing.T) {
		oldTimeout := ctlTimeout
		ctlTimeout = time.Second
		defer func() { ctlTimeout = oldTimeout }()
		marker := filepath.Join(t.TempDir(), "ctl-started")
		script := fmt.Sprintf("#!/bin/sh\nprintf started > %q\nwhile :; do :; done\n", marker)
		if err := os.WriteFile(p.soloistBinary(), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if (app{}).playbackIdle(ctx, p, config{}) {
			t.Fatal("stalled ctl command was treated as idle")
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("stalled ctl command did not start: %v", err)
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("ctl did not return before the caller deadline: %v", err)
		}
	})
}

func TestServiceUnitQuotesExecutableAndContainsNoSecret(t *testing.T) {
	unit := serviceUnit(`/home/mopi/My Tools/soloistd`)
	if !strings.Contains(unit, `ExecStart="/home/mopi/My Tools/soloistd" run`) {
		t.Fatalf("unit has incorrect ExecStart:\n%s", unit)
	}
	if strings.Contains(strings.ToLower(unit), "api-key") {
		t.Fatal("unit must not contain the API key option")
	}
}

func makeArchive(t *testing.T, binary []byte) []byte {
	t.Helper()
	var result bytes.Buffer
	gz := gzip.NewWriter(&result)
	tw := tar.NewWriter(gz)
	header := &tar.Header{Name: "soloist", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return result.Bytes()
}

func testPaths(t *testing.T) paths {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	p, err := resolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func Example_archiveName() {
	name, _ := archiveName("amd64")
	fmt.Println(name)
	// Output: soloist_release_x86_64.tar.gz
}

func TestRunDaemonStartsAllNamedInstances(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Soloist is Linux-only")
	}
	p := testPaths(t)
	cfg := config{APIKey: "secret", Instances: []config{
		{Name: "kitchen", DeviceName: "Kitchen", PipewireDevice: "sink-a"},
		{Name: "bedroom", DeviceName: "Bedroom", PipewireDevice: "sink-b"},
	}}
	if err := saveConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p.soloistBinary()), 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "started")
	t.Setenv("SOLOIST_TEST_LOG", logFile)
	script := `#!/bin/sh
name= pipe= data= cache=
while [ "$#" -gt 0 ]; do
 case "$1" in
 --device-name) name=$2; shift 2;;
 --pipewire-device) pipe=$2; shift 2;;
 --data-dir) data=$2; shift 2;;
 --cache-dir) cache=$2; shift 2;;
 *) shift;;
 esac
done
printf '%s|%s|%s|%s\n' "$name" "$pipe" "$data" "$cache" >> "$SOLOIST_TEST_LOG"
trap 'exit 0' TERM
while :; do sleep 0.05; done
`
	if err := os.WriteFile(p.soloistBinary(), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldURL := downloadBaseURL
	downloadBaseURL = "http://127.0.0.1:1/"
	defer func() { downloadBaseURL = oldURL }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	a := app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr}
	done := make(chan error, 1)
	go func() { done <- a.runDaemon(ctx, nil) }()
	deadline := time.After(2 * time.Second)
	var lines []string
	for len(lines) < 2 {
		select {
		case err := <-done:
			t.Fatalf("daemon exited early: %v; %s", err, stderr.String())
		case <-deadline:
			t.Fatalf("only started %v; %s", lines, stderr.String())
		default:
		}
		data, err := os.ReadFile(logFile)
		if err == nil {
			lines = strings.Split(strings.TrimSpace(string(data)), "\n")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{"Kitchen|sink-a|" + filepath.Join(p.managerData, "instances/kitchen") + "|", "Bedroom|sink-b|" + filepath.Join(p.managerData, "instances/bedroom") + "|", "/soloistd/kitchen", "/soloistd/bedroom"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("startup log %q missing %q", joined, want)
		}
	}
}

func TestMultipleExpiryReportsRefreshOnlyOnce(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Soloist is Linux-only")
	}
	archive, err := archiveName(runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	newBinary := []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'soloist fresh'; exit 0; fi\nsleep 0.1\nexit 0\n")
	body := makeArchive(t, newBinary)
	gets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+archive {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodHead {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		gets++
		_, _ = w.Write(body)
	}))
	defer server.Close()
	oldURL := downloadBaseURL
	downloadBaseURL = server.URL + "/"
	defer func() { downloadBaseURL = oldURL }()
	p := testPaths(t)
	cfg := config{APIKey: "secret", Instances: []config{{Name: "kitchen", DeviceName: "Kitchen"}, {Name: "bedroom", DeviceName: "Bedroom"}}}
	if err := saveConfig(p, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p.soloistBinary()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.soloistBinary(), []byte("#!/bin/sh\nexit 10\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	a := app{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr}
	if err := a.runDaemon(context.Background(), nil); err != nil {
		t.Fatalf("run: %v; stdout: %s; stderr: %s", err, stdout.String(), stderr.String())
	}
	if gets != 1 {
		t.Fatalf("downloaded %d times, want once", gets)
	}
}
