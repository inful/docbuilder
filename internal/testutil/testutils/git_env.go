package helpers

import (
	"fmt"
	"os"
)

// ClearGitEnv removes the git environment variables that a git hook
// exports. In a linked worktree GIT_DIR points at the git directory of
// that worktree, so a test that runs "git init", "git config" or "git
// add" would work on the repository under test instead of its own
// temporary directory: the shared git directory was left with core.bare
// and core.worktree set, and the index of the worktree was emptied.
func ClearGitEnv() {
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		if err := os.Unsetenv(key); err != nil {
			panic(fmt.Sprintf("unset %s: %v", key, err))
		}
	}
}
