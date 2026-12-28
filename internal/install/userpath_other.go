//go:build !windows

package install

import (
	"os"
	"path/filepath"
)

// Shell start-up files are never edited: on Linux and macOS lca only tells the user what to add.
func addToUserPath(string) (bool, error)      { return false, nil }
func removeFromUserPath(string) (bool, error) { return false, nil }

func onPath(dir string) bool {
	for _, e := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.Clean(e) == filepath.Clean(dir) {
			return true
		}
	}
	return false
}
