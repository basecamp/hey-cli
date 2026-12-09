package cmd

import (
	"fmt"
	"os"
	"testing"
)

// Tests here open the local mail store, which defaults to the developer's real one, so
// no test in this package may resolve the data directory: XDG_DATA_HOME, HEY_DB_PATH
// and HEY_AVATARS_DIR all point into a temporary directory for the whole run.
func TestMain(m *testing.M) {
	dataHome, err := os.MkdirTemp("", "hey-cmd-tests-data-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "could not create a temporary data directory:", err)
		os.Exit(1)
	}
	if err := isolateDataDir(dataHome); err != nil {
		fmt.Fprintln(os.Stderr, "could not isolate the data directory:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dataHome)
	os.Exit(code)
}

func isolateDataDir(dataHome string) error {
	for name, value := range map[string]string{
		"XDG_DATA_HOME":   dataHome,
		"HEY_DB_PATH":     "",
		"HEY_AVATARS_DIR": "",
	} {
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	return nil
}
