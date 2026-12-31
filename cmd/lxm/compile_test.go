package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/aiyor/lxm/internal/provider/fake"
)

// TestRun_Compile_RejectsManifestPlanWouldReject pins the review finding that
// `lxm compile` must enforce the same semantic validation as plan/apply (for
// example the container-disk guards, issue #72).
func TestRun_Compile_RejectsManifestPlanWouldReject(t *testing.T) {
	dir := t.TempDir()
	block := filepath.Join(dir, "block.yaml")
	if err := os.WriteFile(block, []byte(`schema: lxm/config/v2
name: web
type: container
image: local:ubuntu/24.04
disks:
  - name: wal
    size: 20GiB
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"compile", block}, &stdout, &stderr, fake.New()); code != 3 {
		t.Fatalf("compile of a block-mode container disk returned %d, want 3. stderr=%s", code, stderr.String())
	}

	fs := filepath.Join(dir, "fs.yaml")
	if err := os.WriteFile(fs, []byte(`schema: lxm/config/v2
name: web2
type: container
image: local:ubuntu/24.04
disks:
  - name: data
    size: 20GiB
    path: /var/lib/data
`), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"compile", fs}, &stdout, &stderr, fake.New()); code != 0 {
		t.Fatalf("compile of a container filesystem disk returned %d: %s", code, stderr.String())
	}
}

// TestRun_Compile_BaseManifestProbedAlone pins the round-2 fix: a base: true
// manifest compiles individually (docs CI runs exactly that command) even
// though it is not standalone-loadable.
func TestRun_Compile_BaseManifestProbedAlone(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "_base.yaml")
	if err := os.WriteFile(base, []byte(`schema: lxm/config/v2
base: true
image: local:ubuntu/24.04
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"compile", base}, &stdout, &stderr, fake.New()); code != 0 {
		t.Fatalf("compile of a base manifest returned %d: %s", code, stderr.String())
	}
}
