//go:build !(linux || darwin)

package store

func checkDiskSpace(_ string, _ int64) error {
	return nil
}
