//go:build integration

package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
)

// settingKey is a key of the run's own, so a test never touches
// embed_model, which the migration role deletes when the test ends:
// mnemo_app cannot.
func settingKey(t *testing.T, admin *pgx.Conn) string {
	t.Helper()
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	key := "test_" + hex.EncodeToString(b)
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DELETE FROM instance_settings WHERE key = $1", key)
	})
	return key
}

func TestSettings_EmbedModelMismatchFails(t *testing.T) {
	admin, pool := migratedDB(t)
	key := settingKey(t, admin)

	if err := EnsureSetting(t.Context(), pool, key, "model-a"); err != nil {
		t.Fatalf("first EnsureSetting: %v", err)
	}
	if err := EnsureSetting(t.Context(), pool, key, "model-a"); err != nil {
		t.Errorf("EnsureSetting with the stored value: %v, want nil", err)
	}
	err := EnsureSetting(t.Context(), pool, key, "model-b")
	if !errors.Is(err, ErrSettingMismatch) || !strings.Contains(err.Error(), `"model-a"`) || !strings.Contains(err.Error(), `"model-b"`) {
		t.Errorf("EnsureSetting with another value: %v, want ErrSettingMismatch naming model-a and model-b", err)
	}
}

func TestSettings_ConcurrentFirstWritesBothSucceed(t *testing.T) {
	admin, pool := migratedDB(t)
	key := settingKey(t, admin)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() { errs[i] = EnsureSetting(t.Context(), pool, key, "same") })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("start %d: %v, want nil", i, err)
		}
	}
}
