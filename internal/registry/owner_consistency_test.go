package registry

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestOwnerWindowBoundaryWithFixedClock 用固定时钟覆盖恰好 12h 及前后 1ns：
// now-CreatedAt <= 12h 允许，> 12h 一律拒绝。
func TestOwnerWindowBoundaryWithFixedClock(t *testing.T) {
	base := time.Unix(1700000000, 0)
	reg := New()
	reg.SetClock(func() time.Time { return base })
	if _, err := reg.RegisterOwned("https://github.com/o/b.git", "b", "main", "github", nil, false, "hash-b"); err != nil {
		t.Fatalf("RegisterOwned: %v", err)
	}

	cases := []struct {
		name    string
		offset  time.Duration
		wantErr error
	}{
		{"1ns_before_deadline", OwnerWindow - time.Nanosecond, nil},
		{"exactly_12h", OwnerWindow, nil},
		{"1ns_after_deadline", OwnerWindow + time.Nanosecond, ErrOwnerWindowExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg.SetClock(func() time.Time { return base.Add(tc.offset) })
			ref := "v-" + tc.name
			updated, err := reg.UpdateOwned("b", "hash-b", SitePatch{Ref: &ref})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("UpdateOwned err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if updated != nil {
					t.Fatalf("rejected update returned %+v", updated)
				}
				site, getErr := reg.Get("b")
				if getErr != nil || site.Ref == ref {
					t.Fatalf("rejected update mutated site: %+v err=%v", site, getErr)
				}
				if err := reg.SetHiddenOwned("b", "hash-b", true); !errors.Is(err, ErrOwnerWindowExpired) {
					t.Fatalf("SetHiddenOwned err = %v, want ErrOwnerWindowExpired", err)
				}
				if err := reg.RemoveOwned("b", "hash-b"); !errors.Is(err, ErrOwnerWindowExpired) {
					t.Fatalf("RemoveOwned err = %v, want ErrOwnerWindowExpired", err)
				}
				return
			}
			if updated.Ref != ref {
				t.Fatalf("updated ref = %q, want %q", updated.Ref, ref)
			}
		})
	}
}

// TestOwnerCheckRunsAgainstCurrentRecordUnderWriteLock 验证写操作在写锁内重新定位
// 当前记录并核对归属：即使调用方持有旧记录的 ownerHash，当前记录已换主/无归属或
// 窗口已过，写入也必须被拒绝且不改动站点。
func TestOwnerCheckRunsAgainstCurrentRecordUnderWriteLock(t *testing.T) {
	reg := New()
	if _, err := reg.RegisterOwned("https://github.com/o/a.git", "a", "main", "github", nil, false, "old-hash"); err != nil {
		t.Fatalf("RegisterOwned: %v", err)
	}
	// 模拟调用方先读到旧记录（旧归属）。
	if _, err := reg.Get("a"); err != nil {
		t.Fatalf("Get stale: %v", err)
	}
	// 站点被删除后由另一位创建者重新注册同一 pathid。
	if err := reg.RemoveOwned("a", "old-hash"); err != nil {
		t.Fatalf("RemoveOwned: %v", err)
	}
	if _, err := reg.RegisterOwned("https://github.com/o/a.git", "a", "main", "github", nil, false, "new-hash"); err != nil {
		t.Fatalf("re-register: %v", err)
	}

	ref := "hijack"
	if _, err := reg.UpdateOwned("a", "old-hash", SitePatch{Ref: &ref}); !errors.Is(err, ErrOwnerMismatch) {
		t.Fatalf("stale owner UpdateOwned err = %v, want ErrOwnerMismatch", err)
	}
	hidden := true
	if err := reg.SetHiddenOwned("a", "old-hash", hidden); !errors.Is(err, ErrOwnerMismatch) {
		t.Fatalf("stale owner SetHiddenOwned err = %v, want ErrOwnerMismatch", err)
	}
	if err := reg.RemoveOwned("a", "old-hash"); !errors.Is(err, ErrOwnerMismatch) {
		t.Fatalf("stale owner RemoveOwned err = %v, want ErrOwnerMismatch", err)
	}
	site, err := reg.Get("a")
	if err != nil || site.Ref != "main" || site.Hidden || site.OwnerHash != "new-hash" {
		t.Fatalf("stale owner mutated current record: %+v err=%v", site, err)
	}
	// 新归属可以正常修改。
	if _, err := reg.UpdateOwned("a", "new-hash", SitePatch{Ref: &ref}); err != nil {
		t.Fatalf("new owner UpdateOwned: %v", err)
	}
}

// TestWriteLockedOwnerCheckSeesUpdatedClock 验证窗口判定在写锁内读取当前时钟：
// 写操作在核对前被阻塞时把时钟推进到 12h 之后，释放后必须按最新时钟拒绝，
// 而不是沿用请求进入时读取的旧时间。
func TestWriteLockedOwnerCheckSeesUpdatedClock(t *testing.T) {
	base := time.Unix(1700000000, 0)
	var nowNs atomic.Int64
	nowNs.Store(base.UnixNano())
	reg := New()
	reg.SetClock(func() time.Time { return time.Unix(0, nowNs.Load()) })
	if _, err := reg.RegisterOwned("https://github.com/o/a.git", "a", "main", "github", nil, false, "hash-a"); err != nil {
		t.Fatalf("RegisterOwned: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	reg.testHookBeforeOwnerCheck = func() {
		close(entered)
		<-release
	}
	done := make(chan error, 1)
	ref := "late"
	go func() {
		_, err := reg.UpdateOwned("a", "hash-a", SitePatch{Ref: &ref})
		done <- err
	}()
	<-entered
	// 写操作已持有写锁并通过校验前钩子；此时推进时钟到截止之后。
	nowNs.Store(base.Add(OwnerWindow + time.Nanosecond).UnixNano())
	close(release)
	if err := <-done; !errors.Is(err, ErrOwnerWindowExpired) {
		t.Fatalf("UpdateOwned err = %v, want ErrOwnerWindowExpired", err)
	}
	reg.testHookBeforeOwnerCheck = nil
	site, err := reg.Get("a")
	if err != nil || site.Ref != "main" {
		t.Fatalf("expired write mutated site: %+v err=%v", site, err)
	}
}

// TestConcurrentWriteConsistency 在 -race 下并发混合三种写操作与越权请求：
// 合法令牌的写入不能破坏状态，越权令牌一律被拒绝，最终删除后不可再写入。
func TestConcurrentWriteConsistency(t *testing.T) {
	reg := New()
	if _, err := reg.RegisterOwned("https://github.com/o/c.git", "c", "main", "github", nil, false, "owner-hash"); err != nil {
		t.Fatalf("RegisterOwned: %v", err)
	}
	const workers = 24
	var wg sync.WaitGroup
	errs := make(chan error, workers*4)

	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			wrong := fmt.Sprintf("wrong-%d", i)
			for j := 0; j < 5; j++ {
				ref := fmt.Sprintf("branch-%d-%d", i, j)
				// 越权写入必须始终被拒绝（或站点已删除）。
				if _, err := reg.UpdateOwned("c", wrong, SitePatch{Ref: &ref}); err == nil {
					errs <- fmt.Errorf("wrong owner UpdateOwned succeeded")
				} else if !errors.Is(err, ErrOwnerMismatch) && !errors.Is(err, ErrNotFound) {
					errs <- fmt.Errorf("wrong owner UpdateOwned unexpected err: %w", err)
				}
				if err := reg.SetHiddenOwned("c", wrong, true); err == nil {
					errs <- fmt.Errorf("wrong owner SetHiddenOwned succeeded")
				} else if !errors.Is(err, ErrOwnerMismatch) && !errors.Is(err, ErrNotFound) {
					errs <- fmt.Errorf("wrong owner SetHiddenOwned unexpected err: %w", err)
				}
				// 合法写入：错误只能是站点已被并发删除。
				if _, err := reg.UpdateOwned("c", "owner-hash", SitePatch{Ref: &ref}); err != nil && !errors.Is(err, ErrNotFound) {
					errs <- fmt.Errorf("valid UpdateOwned unexpected err: %w", err)
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		time.Sleep(200 * time.Microsecond)
		if err := reg.RemoveOwned("c", "owner-hash"); err != nil && !errors.Is(err, ErrNotFound) {
			errs <- fmt.Errorf("RemoveOwned unexpected err: %w", err)
		}
	}()
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
	if _, err := reg.Get("c"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("site still exists after concurrent delete: %v", err)
	}
	if err := reg.SetHiddenOwned("c", "owner-hash", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("write after delete err = %v, want ErrNotFound", err)
	}
}
