// Test Chomikuj filesystem interface
package chomikuj_test

import (
	"testing"

	"github.com/rclone/rclone/backend/chomikuj"
	"github.com/rclone/rclone/fstest/fstests"
)

// TestIntegration runs integration tests against the remote
func TestIntegration(t *testing.T) {
	fstests.Run(t, &fstests.Opt{
		RemoteName: "TestChomikuj:",
		NilObject:  (*chomikuj.Object)(nil),
	})
}
