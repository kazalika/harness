//go:build !unix

package store

import "os"

func removeAllForceWritable(root string) error {
	// On Windows os.Remove handles the read-only attribute.
	return os.RemoveAll(root)
}
