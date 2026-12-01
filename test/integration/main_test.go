package integration

import (
	"os"
	"testing"

	testutils "git.home.luguber.info/inful/docbuilder/internal/testutil/testutils"
)

// TestMain clears the git environment before the tests run: a git hook
// exports GIT_DIR, and in a linked worktree it points at the git
// directory of that worktree. A test that runs "git init" would then
// reinitialize the repository under test instead of its own temporary
// directory, and leave the checkout of the developer broken.
func TestMain(m *testing.M) {
	testutils.ClearGitEnv()
	os.Exit(m.Run())
}
