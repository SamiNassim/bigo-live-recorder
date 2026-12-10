package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLanguagePreferencePersistenceAndLegacyDefault(t *testing.T) {
	dir := t.TempDir()
	// Existing installations have no language field: retain automatic detection.
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"theme":"system","native_device_id":"synthetic-device"}`), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if store.Config().Language != "" {
		t.Fatal("an existing configuration no longer follows system preferences")
	}
	for _, language := range []string{"zh", "zh-Hant", "en", ""} {
		cfg := store.Config()
		cfg.Language = language
		if err := store.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		store, err = Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if store.Config().Language != language {
			t.Fatal("language did not survive reopening", language)
		}
	}
	cfg := store.Config()
	cfg.Language = "unsupported"
	if err := store.SaveConfig(cfg); err == nil || store.Config().Language != "" {
		t.Fatal("an unsupported language was saved")
	}
}
