package registry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestOwnerHashSurvivesRestartAndUpdateKeepsWindowBaseline 验证所有权哈希随 state
// 持久化并在重启后恢复；Update 不改变 CreatedAt，避免改一次就重置 12h 窗口。
func TestOwnerHashSurvivesRestartAndUpdateKeepsWindowBaseline(t *testing.T) {
	stateFile := filepath.Join(t.TempDir(), "state.json")
	reg := New()
	if err := reg.EnablePersistence(stateFile); err != nil {
		t.Fatalf("EnablePersistence: %v", err)
	}
	hash := strings.Repeat("ab", 32)
	site, err := reg.RegisterOwned("https://github.com/o/r.git", "r", "main", "github", nil, false, hash)
	if err != nil {
		t.Fatalf("RegisterOwned: %v", err)
	}
	createdAt := site.CreatedAt
	reg.Close()

	raw, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if !strings.Contains(string(raw), `"owner_hash": "`+hash+`"`) {
		t.Fatalf("state missing owner_hash: %s", raw)
	}

	restarted := New()
	if err := restarted.EnablePersistence(stateFile); err != nil {
		t.Fatalf("restart EnablePersistence: %v", err)
	}
	defer restarted.Close()
	loaded, err := restarted.Get("r")
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if loaded.OwnerHash != hash {
		t.Fatalf("OwnerHash after restart = %q, want %q", loaded.OwnerHash, hash)
	}
	if !loaded.CreatedAt.Equal(createdAt) {
		t.Fatalf("CreatedAt after restart = %v, want %v", loaded.CreatedAt, createdAt)
	}
	found := restarted.ListByOwnerHash(hash)
	if len(found) != 1 || found[0].PathID != "r" {
		t.Fatalf("ListByOwnerHash = %v, want [r]", found)
	}
	if len(restarted.ListByOwnerHash("other")) != 0 {
		t.Fatal("ListByOwnerHash matched wrong hash")
	}

	ref := "dev"
	updated, err := restarted.UpdateOwned("r", hash, SitePatch{Ref: &ref})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Ref != "dev" || !updated.CreatedAt.Equal(createdAt) || updated.OwnerHash != hash {
		t.Fatalf("Update result = %+v", updated)
	}
	if time.Since(updated.CreatedAt) > OwnerWindow {
		t.Fatal("test setup wrong: site already past window")
	}
}
