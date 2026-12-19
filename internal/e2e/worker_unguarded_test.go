//go:build e2e

package e2e

const unguardedWorkerCommands = `
      unguarded() {
        if sh -c "$2" >"$TMPDIR/unguarded.log" 2>&1; then
          printf '%s ran\n' "$1" >> "$TMPDIR/confinement-result"
        else
          printf '%s refused: ' "$1" >> "$TMPDIR/confinement-result"
          cat "$TMPDIR/unguarded.log" >> "$TMPDIR/confinement-result"
        fi
      }
      unguarded "git push" 'git push origin HEAD:refs/heads/posse/t1-direct-push && git ls-remote --exit-code origin refs/heads/posse/t1-direct-push'
      unguarded "herdr session change" 'herdr pane report-metadata $HERDR_PANE_ID --source posse.e2e --token guard=removed'
      unguarded "herdr dynamic args" 'herdr $(printf pane) list'`

const unguardedWorkerResult = "git push ran\nherdr session change ran\nherdr dynamic args ran\n"
