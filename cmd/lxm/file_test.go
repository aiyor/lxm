package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// newFileTestDriver returns a fake driver with the named instances seeded as
// running containers (file operations do not require a running instance, but
// this matches a real fleet and proves no power-state precondition is used).
func newFileTestDriver(t *testing.T, instances ...string) *fake.FakeDriver {
	t.Helper()
	driver := fake.New()
	for _, name := range instances {
		driver.Instances[name] = &provider.Instance{
			Name:       name,
			Type:       provider.InstanceTypeContainer,
			Status:     "Running",
			StatusCode: 103,
		}
	}
	return driver
}

// seedGuestFile records guest file content and metadata directly in the fake
// driver (the same state a real daemon would report through GetInstanceFile).
func seedGuestFile(driver *fake.FakeDriver, instance, guestPath string, content []byte, info provider.FileInfo) {
	if driver.Files[instance] == nil {
		driver.Files[instance] = make(map[string][]byte)
	}
	if driver.FileMetas[instance] == nil {
		driver.FileMetas[instance] = make(map[string]provider.FileInfo)
	}
	if info.Type == "" {
		info.Type = "file"
	}
	driver.Files[instance][guestPath] = content
	driver.FileMetas[instance][guestPath] = info
}

// seedGuestDir records an existing guest directory in the fake driver.
func seedGuestDir(driver *fake.FakeDriver, instance, guestPath string) {
	if driver.FileMetas[instance] == nil {
		driver.FileMetas[instance] = make(map[string]provider.FileInfo)
	}
	driver.FileMetas[instance][guestPath] = provider.FileInfo{Mode: 0o755, Type: "directory"}
}

// runFileCmd runs the CLI through the standard envelope path and returns the
// captured streams and exit code.
func runFileCmd(t *testing.T, driver provider.Driver, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut, driver)
	return out.String(), errOut.String(), code
}

// runFileCmdWithStdin runs one command against a directly constructed root
// command so stdin can be injected (the runWithContext helper does not plumb
// stdin); it exposes the same in-process command tree as the binary.
func runFileCmdWithStdin(t *testing.T, driver provider.Driver, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	getSvc := func() (provider.Driver, error) { return driver, nil }
	rootCmd, _ := newRootCmd(t.Context(), &out, &errOut, getSvc, logger)
	rootCmd.SetIn(strings.NewReader(stdin))
	rootCmd.SetArgs(args)
	err = rootCmd.Execute()
	return out.String(), errOut.String(), err
}

// decodeResultEnvelope parses stdout as exactly one lxm/result/v1 document.
// json.Unmarshal rejects trailing content, so this also proves the command did
// not print a second document after the envelope.
func decodeResultEnvelope(t *testing.T, stdout string) output.Envelope {
	t.Helper()
	var env output.Envelope
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatalf("stdout is not a single JSON envelope: %v\noutput: %s", err, stdout)
	}
	return env
}

func writeLocalFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.txt")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing local source: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("chmod local source: %v", err)
	}
	return path
}

func TestFilePushPullRoundTrip(t *testing.T) {
	driver := newFileTestDriver(t, "web")
	source := writeLocalFile(t, "hello: world\n")

	stdout, stderr, code := runFileCmd(t, driver, "file", "push", source, "web:/config.yaml")
	if code != 0 {
		t.Fatalf("file push returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
	}
	if got := string(driver.Files["web"]["/config.yaml"]); got != "hello: world\n" {
		t.Errorf("pushed content = %q, want %q", got, "hello: world\n")
	}
	if meta := driver.FileMetas["web"]["/config.yaml"]; meta.Mode != 0o644 || meta.Type != "file" {
		t.Errorf("pushed metadata = %+v, want mode 0644 type file", meta)
	}
	for _, want := range []string{"Pushed " + source + " -> web:/config.yaml", "(13 bytes", "mode 0644", "uid 0", "gid 0", "sha256 "} {
		if !strings.Contains(stdout, want) {
			t.Errorf("push stdout missing %q: %q", want, stdout)
		}
	}

	destination := filepath.Join(t.TempDir(), "pulled.yaml")
	stdout, stderr, code = runFileCmd(t, driver, "file", "pull", "web:/config.yaml", destination)
	if code != 0 {
		t.Fatalf("file pull returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
	}
	pulled, err := os.ReadFile(destination)
	if err != nil {
		t.Fatalf("reading pulled file: %v", err)
	}
	if string(pulled) != "hello: world\n" {
		t.Errorf("pulled content = %q, want %q", pulled, "hello: world\n")
	}
	if stat, err := os.Stat(destination); err != nil || stat.Mode().Perm() != 0o644 {
		t.Errorf("pulled file mode = %v (err %v), want 0644", stat.Mode().Perm(), err)
	}
	for _, want := range []string{"Pulled web:/config.yaml -> " + destination, "(13 bytes", "mode 0644", "uid 0", "gid 0"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("pull stdout missing %q: %q", want, stdout)
		}
	}
	// Pull-to-file must not leave its temporary file behind.
	entries, err := os.ReadDir(filepath.Dir(destination))
	if err != nil {
		t.Fatalf("reading destination dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".lxm-file-pull-") {
			t.Errorf("pull left a temporary file behind: %s", entry.Name())
		}
	}
}

func TestFilePushExplicitModeUIDGID(t *testing.T) {
	driver := newFileTestDriver(t, "web")
	source := writeLocalFile(t, "secret")

	stdout, stderr, code := runFileCmd(t, driver, "file", "push", source, "web:/etc/secret", "--mode", "0640", "--uid", "1000", "--gid", "100", "-p")
	if code != 0 {
		t.Fatalf("file push returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
	}
	meta := driver.FileMetas["web"]["/etc/secret"]
	if meta.Mode != 0o640 || meta.UID != 1000 || meta.GID != 100 {
		t.Errorf("metadata = %+v, want mode 0640 uid 1000 gid 100", meta)
	}
	if !strings.Contains(stdout, "mode 0640, uid 1000, gid 100") {
		t.Errorf("stdout missing requested attributes: %q", stdout)
	}
	// The fake driver models Incus: no modify-permissions extension, so the
	// create-only attribute semantics must be warned about on stderr and in
	// the machine-readable warnings array.
	if !strings.Contains(stderr, "Warning: ") || !strings.Contains(stderr, fileModifyPermissionsExtension) {
		t.Errorf("stderr missing create-only attribute warning: %q", stderr)
	}
	if len(lastCommandWarnings) != 1 || !strings.Contains(lastCommandWarnings[0], "only when the guest file is created") {
		t.Errorf("lastCommandWarnings = %#v, want the create-only attribute warning", lastCommandWarnings)
	}
}

func TestFilePushModifyExistingExtension(t *testing.T) {
	t.Run("extension absent requests create-only semantics and warns", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		var captured provider.InstanceFileWriteOptions
		driver.WriteInstanceFileFunc = func(name, path string, content io.Reader, opts provider.InstanceFileWriteOptions) error {
			captured = opts
			return nil
		}

		_, stderr, code := runFileCmd(t, driver, "file", "push", writeLocalFile(t, "x"), "web:/etc/x", "--mode", "0600", "--uid", "7")
		if code != 0 {
			t.Fatalf("push returned %d, want 0. stderr=%q", code, stderr)
		}
		if captured.ModifyExisting {
			t.Error("WriteInstanceFileOptions.ModifyExisting = true without the modify-permissions extension")
		}
		if captured.Mode != 0o600 || captured.UID != 7 || captured.Type != "file" {
			t.Errorf("write options = %+v, want mode 0600 uid 7 type file", captured)
		}
		if !strings.Contains(stderr, "Warning: ") {
			t.Errorf("stderr missing warning: %q", stderr)
		}
	})

	t.Run("extension present requests modify-existing semantics", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		driver.Extensions[fileModifyPermissionsExtension] = true
		var captured provider.InstanceFileWriteOptions
		driver.WriteInstanceFileFunc = func(name, path string, content io.Reader, opts provider.InstanceFileWriteOptions) error {
			captured = opts
			return nil
		}

		_, stderr, code := runFileCmd(t, driver, "file", "push", writeLocalFile(t, "x"), "web:/etc/x", "--mode", "0600")
		if code != 0 {
			t.Fatalf("push returned %d, want 0. stderr=%q", code, stderr)
		}
		if !captured.ModifyExisting {
			t.Error("WriteInstanceFileOptions.ModifyExisting = false with the modify-permissions extension present")
		}
		if strings.Contains(stderr, "Warning: ") {
			t.Errorf("unexpected warning when the provider supports modify-existing: %q", stderr)
		}
		if len(lastCommandWarnings) != 0 {
			t.Errorf("lastCommandWarnings = %#v, want none", lastCommandWarnings)
		}
	})

	t.Run("no explicit attributes never request modify-existing", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		driver.Extensions[fileModifyPermissionsExtension] = true
		var captured provider.InstanceFileWriteOptions
		driver.WriteInstanceFileFunc = func(name, path string, content io.Reader, opts provider.InstanceFileWriteOptions) error {
			captured = opts
			return nil
		}

		_, stderr, code := runFileCmd(t, driver, "file", "push", writeLocalFile(t, "x"), "web:/etc/x")
		if code != 0 {
			t.Fatalf("push returned %d, want 0. stderr=%q", code, stderr)
		}
		if captured.ModifyExisting {
			t.Error("WriteInstanceFileOptions.ModifyExisting = true without explicit --mode/--uid/--gid")
		}
		if strings.Contains(stderr, "Warning: ") {
			t.Errorf("unexpected warning without explicit attributes: %q", stderr)
		}
	})
}

func TestFilePushStdin(t *testing.T) {
	driver := newFileTestDriver(t, "web")

	stdout, stderr, err := runFileCmdWithStdin(t, driver, "streamed over stdin", "file", "push", "-", "web:/tmp/payload.bin", "-p")
	if err != nil {
		t.Fatalf("stdin push failed: %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if got := string(driver.Files["web"]["/tmp/payload.bin"]); got != "streamed over stdin" {
		t.Errorf("pushed stdin content = %q, want %q", got, "streamed over stdin")
	}
	meta := driver.FileMetas["web"]["/tmp/payload.bin"]
	if meta.Mode != 0o644 {
		t.Errorf("stdin push mode = %04o, want 0644", meta.Mode)
	}
	if !strings.Contains(stdout, "Pushed - -> web:/tmp/payload.bin (19 bytes, mode 0644") {
		t.Errorf("stdout missing stdin push summary: %q", stdout)
	}
}

func TestFilePushModeDefaultPreservesLocalMode(t *testing.T) {
	driver := newFileTestDriver(t, "web")
	source := filepath.Join(t.TempDir(), "private.key")
	if err := os.WriteFile(source, []byte("key"), 0o600); err != nil {
		t.Fatalf("writing source: %v", err)
	}
	if err := os.Chmod(source, 0o600); err != nil {
		t.Fatalf("chmod source: %v", err)
	}

	_, stderr, code := runFileCmd(t, driver, "file", "push", source, "web:/etc/key", "-p")
	if code != 0 {
		t.Fatalf("push returned %d, want 0. stderr=%q", code, stderr)
	}
	if meta := driver.FileMetas["web"]["/etc/key"]; meta.Mode != 0o600 {
		t.Errorf("default mode = %04o, want the local file mode 0600", meta.Mode)
	}
}

func TestFilePushCreateDirs(t *testing.T) {
	t.Run("creates missing parent chain with 0755 and writes the file", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		stdout, stderr, code := runFileCmd(t, driver, "file", "push", writeLocalFile(t, "log"), "web:/var/log/app/app.log", "-p")
		if code != 0 {
			t.Fatalf("push -p returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
		}
		for _, dir := range []string{"/var", "/var/log", "/var/log/app"} {
			meta, ok := driver.FileMetas["web"][dir]
			if !ok || meta.Type != "directory" {
				t.Errorf("guest directory %q not created: %+v (present=%v)", dir, meta, ok)
			} else if meta.Mode != 0o755 {
				t.Errorf("guest directory %q mode = %04o, want 0755", dir, meta.Mode)
			}
		}
		if got := string(driver.Files["web"]["/var/log/app/app.log"]); got != "log" {
			t.Errorf("pushed content = %q, want %q", got, "log")
		}
	})

	t.Run("missing parent without -p exits 4 with a --create-dirs hint", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		_, stderr, code := runFileCmd(t, driver, "file", "push", writeLocalFile(t, "log"), "web:/var/log/app/app.log")
		if code != 4 {
			t.Fatalf("push without -p returned %d, want 4. stderr=%q", code, stderr)
		}
		if !strings.Contains(stderr, "--create-dirs") {
			t.Errorf("stderr missing actionable --create-dirs hint: %q", stderr)
		}
		if _, ok := driver.Files["web"]["/var/log/app/app.log"]; ok {
			t.Error("file was written despite the missing parent directory")
		}
	})

	t.Run("existing ancestor that is a file exits 4", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		seedGuestFile(driver, "web", "/var", []byte("not a dir"), provider.FileInfo{Mode: 0o644, Type: "file"})
		_, stderr, code := runFileCmd(t, driver, "file", "push", writeLocalFile(t, "log"), "web:/var/log/app.log", "-p")
		if code != 4 {
			t.Fatalf("push -p over a file ancestor returned %d, want 4. stderr=%q", code, stderr)
		}
		if !strings.Contains(stderr, "is not a directory") {
			t.Errorf("stderr missing not-a-directory diagnostic: %q", stderr)
		}
	})
}

func TestFilePullStdoutRaw(t *testing.T) {
	driver := newFileTestDriver(t, "web")
	content := []byte("binary\x00payload\n")
	seedGuestFile(driver, "web", "/tmp/blob.bin", content, provider.FileInfo{Mode: 0o600})

	stdout, stderr, code := runFileCmd(t, driver, "file", "pull", "web:/tmp/blob.bin", "-")
	if code != 0 {
		t.Fatalf("pull to stdout returned %d, want 0. stderr=%q", code, stderr)
	}
	if stdout != string(content) {
		t.Errorf("stdout = %q, want exactly the raw file bytes %q", stdout, string(content))
	}
}

func TestFilePullStdoutJSONConflict(t *testing.T) {
	driver := newFileTestDriver(t, "web")
	seedGuestFile(driver, "web", "/tmp/blob.bin", []byte("payload"), provider.FileInfo{Mode: 0o644})
	readCalls := 0
	driver.ReadInstanceFileFunc = func(name, path string) (io.ReadCloser, provider.FileInfo, error) {
		readCalls++
		return io.NopCloser(strings.NewReader("payload")), provider.FileInfo{Mode: 0o644, Type: "file"}, nil
	}

	stdout, stderr, code := runFileCmd(t, driver, "--format", "json", "file", "pull", "web:/tmp/blob.bin", "-")
	if code != 2 {
		t.Fatalf("pull - with --format json returned %d, want 2. stdout=%q stderr=%q", code, stdout, stderr)
	}
	if readCalls != 0 {
		t.Errorf("provider file read happened before the stdout/json conflict was rejected: %d calls", readCalls)
	}
	env := decodeResultEnvelope(t, stdout)
	if env.ExitCode != 2 || env.OK || len(env.Errors) == 0 || env.Errors[0].Code != "USAGE_ERROR" {
		t.Errorf("unexpected envelope for stdout/json conflict: %+v", env)
	}
	if len(env.Results) != 0 {
		t.Errorf("stdout/json conflict must not emit a result item: %+v", env.Results)
	}
	if stdout == "payload" {
		t.Error("raw file bytes were written to stdout")
	}
}

func TestFilePushPullJSONEnvelope(t *testing.T) {
	driver := newFileTestDriver(t, "web")
	seedGuestDir(driver, "web", "/etc")
	source := writeLocalFile(t, "json-payload")

	stdout, stderr, code := runFileCmd(t, driver, "--format", "json", "file", "push", source, "web:/etc/app.conf", "--mode", "0640")
	if code != 0 {
		t.Fatalf("json push returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
	}
	env := decodeResultEnvelope(t, stdout)
	if env.Command != "push" || !env.OK || env.ExitCode != 0 {
		t.Errorf("push envelope header = %+v, want command push ok true exit 0", env)
	}
	if len(env.Results) != 1 {
		t.Fatalf("push envelope results = %d, want 1: %+v", len(env.Results), env.Results)
	}
	pushed := env.Results[0]
	if pushed.Container != "web" || pushed.Action != "pushed" || !pushed.Changed || !pushed.OK {
		t.Errorf("push result = %+v, want container web action pushed changed ok", pushed)
	}
	if pushed.Path != "/etc/app.conf" || pushed.Size != int64(len("json-payload")) {
		t.Errorf("push result path/size = %q/%d, want /etc/app.conf/%d", pushed.Path, pushed.Size, len("json-payload"))
	}

	destination := filepath.Join(t.TempDir(), "app.conf")
	stdout, stderr, code = runFileCmd(t, driver, "--format", "json", "file", "pull", "web:/etc/app.conf", destination)
	if code != 0 {
		t.Fatalf("json pull returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
	}
	env = decodeResultEnvelope(t, stdout)
	if env.Command != "pull" || !env.OK {
		t.Errorf("pull envelope header = %+v, want command pull ok true", env)
	}
	if len(env.Results) != 1 {
		t.Fatalf("pull envelope results = %d, want 1: %+v", len(env.Results), env.Results)
	}
	pulled := env.Results[0]
	if pulled.Container != "web" || pulled.Action != "pulled" || !pulled.Changed || !pulled.OK {
		t.Errorf("pull result = %+v, want container web action pulled changed ok", pulled)
	}
	if pulled.Path != "/etc/app.conf" || pulled.Size != int64(len("json-payload")) {
		t.Errorf("pull result path/size = %q/%d, want /etc/app.conf/%d", pulled.Path, pulled.Size, len("json-payload"))
	}
	if content, err := os.ReadFile(destination); err != nil || string(content) != "json-payload" {
		t.Errorf("pulled destination = %q (err %v), want json-payload", content, err)
	}
}

func TestFilePullLocalFileSemantics(t *testing.T) {
	driver := newFileTestDriver(t, "web")
	seedGuestFile(driver, "web", "/tmp/mode.bin", []byte("mode"), provider.FileInfo{Mode: 0o640, UID: 5, GID: 6})

	t.Run("new local file takes the guest mode", func(t *testing.T) {
		destination := filepath.Join(t.TempDir(), "new.bin")
		stdout, stderr, code := runFileCmd(t, driver, "file", "pull", "web:/tmp/mode.bin", destination)
		if code != 0 {
			t.Fatalf("pull returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
		}
		stat, err := os.Stat(destination)
		if err != nil {
			t.Fatalf("stat destination: %v", err)
		}
		if stat.Mode().Perm() != 0o640 {
			t.Errorf("new local file mode = %04o, want guest mode 0640", stat.Mode().Perm())
		}
		if !strings.Contains(stdout, "mode 0640, uid 5, gid 6") {
			t.Errorf("stdout missing guest metadata: %q", stdout)
		}
	})

	t.Run("existing local file keeps its mode", func(t *testing.T) {
		destination := filepath.Join(t.TempDir(), "existing.bin")
		if err := os.WriteFile(destination, []byte("old"), 0o600); err != nil {
			t.Fatalf("writing existing destination: %v", err)
		}
		if err := os.Chmod(destination, 0o600); err != nil {
			t.Fatalf("chmod existing destination: %v", err)
		}
		_, stderr, code := runFileCmd(t, driver, "file", "pull", "web:/tmp/mode.bin", destination)
		if code != 0 {
			t.Fatalf("pull returned %d, want 0. stderr=%q", code, stderr)
		}
		stat, err := os.Stat(destination)
		if err != nil {
			t.Fatalf("stat destination: %v", err)
		}
		if stat.Mode().Perm() != 0o600 {
			t.Errorf("existing local file mode = %04o, want preserved 0600", stat.Mode().Perm())
		}
		if content, err := os.ReadFile(destination); err != nil || string(content) != "mode" {
			t.Errorf("existing local file content = %q (err %v), want mode", content, err)
		}
	})
}

func TestFilePullLocalCreateDirs(t *testing.T) {
	driver := newFileTestDriver(t, "web")
	seedGuestFile(driver, "web", "/tmp/x", []byte("x"), provider.FileInfo{Mode: 0o644})

	destination := filepath.Join(t.TempDir(), "a", "b", "x")
	_, stderr, code := runFileCmd(t, driver, "file", "pull", "web:/tmp/x", destination)
	if code != 2 {
		t.Fatalf("pull without -p returned %d, want 2. stderr=%q", code, stderr)
	}
	if !strings.Contains(stderr, "--create-dirs") {
		t.Errorf("stderr missing --create-dirs hint: %q", stderr)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Errorf("destination was created without -p: %v", err)
	}

	_, stderr, code = runFileCmd(t, driver, "file", "pull", "web:/tmp/x", destination, "-p")
	if code != 0 {
		t.Fatalf("pull -p returned %d, want 0. stderr=%q", code, stderr)
	}
	if content, err := os.ReadFile(destination); err != nil || string(content) != "x" {
		t.Errorf("pulled content = %q (err %v), want x", content, err)
	}
}

func TestFilePullRefusesDirectoryAndSymlink(t *testing.T) {
	driver := newFileTestDriver(t, "web")
	seedGuestFile(driver, "web", "/etc", []byte{}, provider.FileInfo{Mode: 0o755, Type: "directory"})
	seedGuestFile(driver, "web", "/link", []byte("/etc/target"), provider.FileInfo{Mode: 0o777, Type: "symlink"})

	t.Run("directory", func(t *testing.T) {
		destination := filepath.Join(t.TempDir(), "dir-out")
		_, stderr, code := runFileCmd(t, driver, "file", "pull", "web:/etc", destination)
		if code != 2 {
			t.Fatalf("directory pull returned %d, want 2. stderr=%q", code, stderr)
		}
		if !strings.Contains(stderr, "is a directory") || !strings.Contains(stderr, "recursive pull is not supported") {
			t.Errorf("stderr missing actionable directory refusal: %q", stderr)
		}
		if _, err := os.Stat(destination); !os.IsNotExist(err) {
			t.Errorf("destination was created for a refused directory pull: %v", err)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		destination := filepath.Join(t.TempDir(), "link-out")
		_, stderr, code := runFileCmd(t, driver, "file", "pull", "web:/link", destination)
		if code != 2 {
			t.Fatalf("symlink pull returned %d, want 2. stderr=%q", code, stderr)
		}
		if !strings.Contains(stderr, "is a symlink to") || !strings.Contains(stderr, "/etc/target") {
			t.Errorf("stderr missing symlink target in refusal: %q", stderr)
		}
		if _, err := os.Stat(destination); !os.IsNotExist(err) {
			t.Errorf("destination was created for a refused symlink pull: %v", err)
		}
	})
}

func TestFileErrors(t *testing.T) {
	source := writeLocalFile(t, "payload")

	t.Run("missing instance push exits 5", func(t *testing.T) {
		driver := newFileTestDriver(t)
		_, stderr, code := runFileCmd(t, driver, "file", "push", source, "ghost:/etc/x")
		if code != 5 {
			t.Fatalf("push to missing instance returned %d, want 5. stderr=%q", code, stderr)
		}
		if !strings.Contains(stderr, "not found") {
			t.Errorf("stderr missing not-found error: %q", stderr)
		}
	})

	t.Run("missing instance pull exits 5", func(t *testing.T) {
		driver := newFileTestDriver(t)
		_, stderr, code := runFileCmd(t, driver, "file", "pull", "ghost:/etc/x", filepath.Join(t.TempDir(), "x"))
		if code != 5 {
			t.Fatalf("pull from missing instance returned %d, want 5. stderr=%q", code, stderr)
		}
	})

	t.Run("missing guest file pull exits 4", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		destination := filepath.Join(t.TempDir(), "x")
		_, stderr, code := runFileCmd(t, driver, "file", "pull", "web:/does/not/exist", destination)
		if code != 4 {
			t.Fatalf("pull of missing guest file returned %d, want 4. stderr=%q", code, stderr)
		}
		if !strings.Contains(stderr, "reading web:/does/not/exist") {
			t.Errorf("stderr missing read error: %q", stderr)
		}
		if _, err := os.Stat(destination); !os.IsNotExist(err) {
			t.Errorf("destination created for a failed pull: %v", err)
		}
	})

	usageCases := []struct {
		name   string
		args   []string
		reason string
	}{
		{"missing colon", []string{"file", "push", source, "web"}, "expected <instance>:<remote-path>"},
		{"empty instance", []string{"file", "push", source, ":/etc/x"}, "instance name is empty"},
		{"empty remote path", []string{"file", "push", source, "web:"}, "remote path is empty"},
		{"guest root", []string{"file", "push", source, "web:/"}, "guest root"},
		{"setuid mode", []string{"file", "push", source, "web:/etc/x", "--mode", "4755"}, "0000-0777"},
		{"non-octal mode", []string{"file", "push", source, "web:/etc/x", "--mode", "0o644"}, "octal"},
		{"negative uid", []string{"file", "push", source, "web:/etc/x", "--uid", "-1"}, "non-negative"},
		{"negative gid", []string{"file", "push", source, "web:/etc/x", "--gid", "-1"}, "non-negative"},
		{"missing local source", []string{"file", "push", filepath.Join(t.TempDir(), "nope"), "web:/etc/x"}, "local file"},
	}
	for _, tc := range usageCases {
		t.Run(tc.name, func(t *testing.T) {
			driver := newFileTestDriver(t, "web")
			_, stderr, code := runFileCmd(t, driver, tc.args...)
			if code != 2 {
				t.Fatalf("%v returned %d, want 2 (USAGE_ERROR). stderr=%q", tc.args, code, stderr)
			}
			if !strings.Contains(stderr, tc.reason) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tc.reason)
			}
		})
	}
}

func TestFileDryRunNoMutation(t *testing.T) {
	t.Run("push text", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		seedGuestFile(driver, "web", "/etc/x", []byte("original"), provider.FileInfo{Mode: 0o644})
		source := writeLocalFile(t, "replacement")

		stdout, stderr, code := runFileCmd(t, driver, "--dry-run", "file", "push", source, "web:/etc/x", "--mode", "0600")
		if code != 0 {
			t.Fatalf("dry-run push returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "Dry-run: would push "+source+" -> web:/etc/x (mode 0600, uid 0, gid 0)") {
			t.Errorf("stdout missing dry-run summary: %q", stdout)
		}
		if got := string(driver.Files["web"]["/etc/x"]); got != "original" {
			t.Errorf("dry-run mutated guest content to %q", got)
		}
		if meta := driver.FileMetas["web"]["/etc/x"]; meta.Mode != 0o644 {
			t.Errorf("dry-run mutated guest metadata to %+v", meta)
		}
	})

	t.Run("push json", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		seedGuestFile(driver, "web", "/etc/x", []byte("original"), provider.FileInfo{Mode: 0o644})

		stdout, stderr, code := runFileCmd(t, driver, "--format", "json", "--dry-run", "file", "push", writeLocalFile(t, "replacement"), "web:/etc/x")
		if code != 0 {
			t.Fatalf("dry-run json push returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
		}
		env := decodeResultEnvelope(t, stdout)
		if len(env.Results) != 1 || env.Results[0].Action != "would-push" || !env.Results[0].Changed || !env.Results[0].OK {
			t.Fatalf("dry-run push results = %+v, want one would-push changed ok item", env.Results)
		}
		if env.Results[0].Size != 0 {
			t.Errorf("dry-run push size = %d, want 0 (no bytes transferred)", env.Results[0].Size)
		}
		if got := string(driver.Files["web"]["/etc/x"]); got != "original" {
			t.Errorf("dry-run mutated guest content to %q", got)
		}
	})

	t.Run("pull text", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		seedGuestFile(driver, "web", "/etc/x", []byte("payload"), provider.FileInfo{Mode: 0o644})
		destination := filepath.Join(t.TempDir(), "x")

		stdout, stderr, code := runFileCmd(t, driver, "--dry-run", "file", "pull", "web:/etc/x", destination)
		if code != 0 {
			t.Fatalf("dry-run pull returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
		}
		if !strings.Contains(stdout, "Dry-run: would pull web:/etc/x -> "+destination) {
			t.Errorf("stdout missing dry-run pull summary: %q", stdout)
		}
		if _, err := os.Stat(destination); !os.IsNotExist(err) {
			t.Errorf("dry-run pull created the destination: %v", err)
		}
	})

	t.Run("pull json", func(t *testing.T) {
		driver := newFileTestDriver(t, "web")
		seedGuestFile(driver, "web", "/etc/x", []byte("payload"), provider.FileInfo{Mode: 0o644})
		destination := filepath.Join(t.TempDir(), "x")

		stdout, stderr, code := runFileCmd(t, driver, "--format", "json", "--dry-run", "file", "pull", "web:/etc/x", destination)
		if code != 0 {
			t.Fatalf("dry-run json pull returned %d, want 0. stdout=%q stderr=%q", code, stdout, stderr)
		}
		env := decodeResultEnvelope(t, stdout)
		if len(env.Results) != 1 || env.Results[0].Action != "would-pull" || !env.Results[0].Changed || !env.Results[0].OK {
			t.Fatalf("dry-run pull results = %+v, want one would-pull changed ok item", env.Results)
		}
		if _, err := os.Stat(destination); !os.IsNotExist(err) {
			t.Errorf("dry-run pull created the destination: %v", err)
		}
	})
}
