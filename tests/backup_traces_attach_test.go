// The trace backup detaches the store's partitions for its second copy. These
// tests run the RENDERED script, with stand-ins for `rclone` and `wget` and a
// temporary directory in place of the store's volume, and hold it to one
// thing: however a run ends, the partitions are attached again.
package tests

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The store is a directory: `attached/<name>` exists while the partition is
// attached. `fail-attach-<name>` and `fail-detach-<name>` make that call fail.
const fakeWget = `#!/bin/sh
for url; do :; done
echo "$url" >>"$FAKE/calls"
name=${url##*name=}
case "$url" in
  */partition/list)
    out=""
    for f in "$FAKE"/attached/*; do
      [ -e "$f" ] && out="$out\"${f##*/}\","
    done
    echo "[${out%,}]" ;;
  */partition/attach*)
    [ -e "$FAKE/fail-attach-$name" ] && exit 1
    [ -e "$FAKE/attached/$name" ] && exit 1
    : >"$FAKE/attached/$name" ;;
  */partition/detach*)
    [ -e "$FAKE/fail-detach-$name" ] && exit 1
    [ -e "$FAKE/attached/$name" ] || exit 1
    rm "$FAKE/attached/$name" ;;
esac
`

// The copy numbered in `fail-copy` exits 7; the one in `hang-copy` says it
// started and then does not end by itself.
const fakeRclone = `#!/bin/sh
echo copy >>"$FAKE/copies"
n=$(wc -l <"$FAKE/copies")
[ -e "$FAKE/fail-copy" ] && [ "$n" -eq "$(cat "$FAKE/fail-copy")" ] && exit 7
if [ -e "$FAKE/hang-copy" ] && [ "$n" -eq "$(cat "$FAKE/hang-copy")" ]; then
  : >"$FAKE/hanging"
  exec sleep 60
fi
exit 0
`

var partitions = []string{"20260101", "20260102", "20260103"}

type fakeStore struct {
	t      *testing.T
	dir    string
	script string
}

func newFakeStore(t *testing.T) *fakeStore {
	t.Helper()

	var script string
	for _, d := range renderedDocs(t, "golden/observability-stack/everything.yaml") {
		if d["kind"] != "CronJob" || dig(d, "metadata", "labels", "observability.backup") != "traces" {
			continue
		}
		cs, _ := dig(d, "spec", "jobTemplate", "spec", "template", "spec", "containers").([]any)
		require.Len(t, cs, 1)
		cmd, _ := cs[0].(map[string]any)["command"].([]any)
		require.Len(t, cmd, 3)
		require.Equal(t, []any{"/bin/sh", "-euc"}, cmd[:2])
		script, _ = cmd[2].(string)
	}
	require.NotEmpty(t, script, "no trace backup job in the golden")

	dir := t.TempDir()
	for _, sub := range []string{"bin", "attached"} {
		require.NoError(t, os.Mkdir(filepath.Join(dir, sub), 0o755))
	}
	for _, p := range partitions {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "partitions", p), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "wget"), []byte(fakeWget), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "rclone"), []byte(fakeRclone), 0o755))

	s := &fakeStore{t: t, dir: dir, script: strings.ReplaceAll(script, "/storage", dir)}
	for _, p := range partitions {
		s.set("attached/"+p, "")
	}

	return s
}

func (s *fakeStore) set(name, content string) {
	s.t.Helper()
	require.NoError(s.t, os.WriteFile(filepath.Join(s.dir, name), []byte(content), 0o644))
}

func (s *fakeStore) has(name string) bool {
	_, err := os.Stat(filepath.Join(s.dir, name))

	return err == nil
}

func (s *fakeStore) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(s.dir, name))

	return string(b)
}

// command runs the script with busybox ash, the job image's shell, where the
// machine has it, else with `sh`. Its own process group, so a test can kill
// the run and its copy together.
func (s *fakeStore) command() (*exec.Cmd, *bytes.Buffer) {
	// A function, not the PATH alone: some busybox builds run their own
	// `wget` applet whatever the PATH says.
	script := "wget() { \"$FAKE/bin/wget\" \"$@\"; }\n" + s.script

	args := []string{"sh", "-euc", script}
	if busybox, err := exec.LookPath("busybox"); err == nil {
		args = []string{busybox, "ash", "-euc", script}
	}

	out := &bytes.Buffer{}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = []string{
		"PATH=" + filepath.Join(s.dir, "bin") + ":" + os.Getenv("PATH"),
		"FAKE=" + s.dir, "STORE_URL=http://store.invalid", "DESTINATION=fake:traces",
		"VM_USERNAME=user", "VM_PASSWORD=password",
	}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second

	return cmd, out
}

func (s *fakeStore) run() (int, string) {
	s.t.Helper()
	cmd, out := s.command()
	_ = cmd.Run()

	return cmd.ProcessState.ExitCode(), out.String()
}

// startHung starts a run and returns once its second copy is under way, with
// every partition detached.
func (s *fakeStore) startHung() (*exec.Cmd, *bytes.Buffer) {
	s.t.Helper()
	s.set("hang-copy", "2")
	cmd, out := s.command()
	require.NoError(s.t, cmd.Start())
	s.t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	require.Eventually(s.t, func() bool { return s.has("hanging") }, 20*time.Second, 20*time.Millisecond)
	for _, p := range partitions {
		require.False(s.t, s.has("attached/"+p))
	}

	return cmd, out
}

func (s *fakeStore) assertAttached(names ...string) {
	s.t.Helper()
	for _, p := range names {
		assert.Truef(s.t, s.has("attached/"+p), "partition %s was left detached", p)
	}
}

func TestTraceBackupAttachesOnEveryExit(t *testing.T) {
	t.Run("ordinary run", func(t *testing.T) {
		s := newFakeStore(t)
		code, out := s.run()
		assert.Zero(t, code, out)
		assert.Equal(t, 2, strings.Count(s.read("copies"), "copy"))
		assert.Equal(t, 3, strings.Count(s.read("calls"), "/detach?"))
		s.assertAttached(partitions...)
	})

	t.Run("second copy fails", func(t *testing.T) {
		s := newFakeStore(t)
		s.set("fail-copy", "2")
		code, out := s.run()
		assert.Equal(t, 7, code, out)
		s.assertAttached(partitions...)
	})

	t.Run("a detach fails half way", func(t *testing.T) {
		s := newFakeStore(t)
		s.set("fail-detach-20260102", "")
		code, out := s.run()
		assert.Equal(t, 1, code, out)
		s.assertAttached(partitions...)
	})

	t.Run("one partition does not attach", func(t *testing.T) {
		s := newFakeStore(t)
		s.set("fail-attach-20260101", "")
		code, out := s.run()
		assert.Equal(t, 1, code, out)
		assert.Contains(t, out, "partition 20260101 is not attached")
		s.assertAttached("20260102", "20260103")
	})

	t.Run("the first exit code is kept when an attach fails too", func(t *testing.T) {
		s := newFakeStore(t)
		s.set("fail-copy", "2")
		s.set("fail-attach-20260101", "")
		code, out := s.run()
		assert.Equal(t, 7, code, out)
		s.assertAttached("20260102", "20260103")
	})

	t.Run("TERM during the second copy", func(t *testing.T) {
		s := newFakeStore(t)
		cmd, out := s.startHung()
		// The shell alone, as the kubelet signals PID 1 alone.
		start := time.Now()
		require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
		_ = cmd.Wait()
		assert.Less(t, time.Since(start), 20*time.Second, "TERM waited for the copy")
		assert.Equal(t, 143, cmd.ProcessState.ExitCode(), out.String())
		s.assertAttached(partitions...)
	})

	t.Run("a killed run is repaired by the next", func(t *testing.T) {
		s := newFakeStore(t)
		cmd, _ := s.startHung()
		require.NoError(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL))
		_ = cmd.Wait()
		require.False(t, s.has("attached/20260101"))

		require.NoError(t, os.Remove(filepath.Join(s.dir, "hang-copy")))
		s.set("calls", "")
		code, out := s.run()
		assert.Zero(t, code, out)
		calls := s.read("calls")
		assert.Less(t, strings.Index(calls, "/attach?"), strings.Index(calls, "/detach?"))
		s.assertAttached(partitions...)
	})

	t.Run("already attached is no error", func(t *testing.T) {
		s := newFakeStore(t)
		// The list call fails to name them, the attach answers with an
		// error, the second list does: the race the script allows for.
		s.set("bin/wget", strings.Replace(fakeWget, `*/partition/list)`,
			"*/partition/list)\n    [ -e \"$FAKE/listed\" ] || { : >\"$FAKE/listed\"; echo '[]'; exit 0; }", 1))
		code, out := s.run()
		assert.Zero(t, code, out)
		assert.NotContains(t, out, "is not attached")
		s.assertAttached(partitions...)
	})
}
