package tests

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSavesBackupPublication(t *testing.T) {
	// A readable archive is not necessarily an ordinary-only archive. Model
	// those outcomes independently, without contacting a Docker daemon.
	const docker = `#!/bin/sh
set -eu
case "$*" in
  *pg_dump*)
    echo fixture-archive
    case "$FAULT" in
      dump) exit 1 ;;
      interrupt) kill -TERM "$PPID" ;;
    esac ;;
  *pg_restore*)
    cat >/dev/null
    case " $* " in
      *' --list '*|*' -l '*)
        echo '220; 1259 16424 TABLE public saves_records postgres'
        echo '3400; 0 16419 TABLE DATA public moderation_decisions postgres'
        case "$FAULT" in
          list) exit 1 ;;
          private) echo '3401; 0 16424 TABLE DATA public saves_records postgres' ;;
        esac ;;
      *) [ "$FAULT" != read ] ;;
    esac ;;
  *) exit 2 ;;
esac
`
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o700))
	for _, fault := range []string{"clean", "dump", "interrupt", "read", "list", "private"} {
		t.Run(fault, func(t *testing.T) {
			dir := t.TempDir()
			stale := []string{"coves-last-failed.dump.partial", "coves-old.dump.partial.abcdef"}
			if fault == "clean" {
				for _, name := range stale {
					require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", "../scripts/pg-backup.sh")
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "CONTAINER=fixture", "BACKUP_DIR=" + dir, "FAULT=" + fault}
			output, err := cmd.CombinedOutput()
			files, readErr := os.ReadDir(dir)
			require.NoError(t, readErr)
			if fault == "clean" {
				require.NoError(t, err, "%s", output)
				for _, name := range stale {
					assert.Contains(t, string(output), "WARNING: stale partial from a failed run: "+filepath.Join(dir, name))
				}
				require.Len(t, files, len(stale)+1)
				dumps, err := filepath.Glob(filepath.Join(dir, "*.dump"))
				require.NoError(t, err)
				require.Len(t, dumps, 1)
				data, err := os.ReadFile(dumps[0])
				require.NoError(t, err)
				assert.Equal(t, "fixture-archive\n", string(data))
				return
			}
			assert.Error(t, err)
			assert.NotContains(t, string(output), "backup verified")
			assert.Empty(t, files, "unverified copy retained")
		})
	}
}
