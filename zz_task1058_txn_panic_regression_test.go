package flashdb_test

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/arriqaaq/flashdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Sentinel business exception raised inside a managed transaction callback.
var errTxnPanicFixBoom = errors.New("txn panic fix: business boom")

const txnPanicFixDir = "tmp_txn_panic_fix_1058"

// recoverPanicValue runs fn and returns the value panicked by fn (nil if the
// function did not panic). It mimics the caller-side recovery described in the
// bug report.
func recoverPanicValue(fn func()) (recovered interface{}) {
	defer func() {
		recovered = recover()
	}()
	fn()
	return nil
}

func openTxnPanicFixDB(t *testing.T, dir string) *flashdb.FlashDB {
	t.Helper()
	require.NoError(t, os.RemoveAll(dir))
	return newTxnPanicFixDB(t, dir)
}

// reopenTxnPanicFixDB opens an existing log directory without deleting it,
// simulating a process restart / database reopen.
func reopenTxnPanicFixDB(t *testing.T, dir string) *flashdb.FlashDB {
	t.Helper()
	return newTxnPanicFixDB(t, dir)
}

func newTxnPanicFixDB(t *testing.T, dir string) *flashdb.FlashDB {
	t.Helper()
	db, err := flashdb.New(&flashdb.Config{Path: dir, NoSync: true})
	require.NoError(t, err)
	return db
}

// seedTxnPanicFixBaseline commits data for every store type so the panic test
// can prove that pre-existing committed state is untouched by an aborted tx.
func seedTxnPanicFixBaseline(t *testing.T, db *flashdb.FlashDB) {
	t.Helper()
	require.NoError(t, db.Update(func(tx *flashdb.Tx) error {
		if err := tx.Set("str-keep", "str-ok"); err != nil {
			return err
		}
		if _, err := tx.HSet("hash-keep", "field-1", "hash-v1"); err != nil {
			return err
		}
		if err := tx.SAdd("set-keep", "member-1"); err != nil {
			return err
		}
		if err := tx.ZAdd("zset-keep", 1.0, "member-1"); err != nil {
			return err
		}
		return nil
	}))
}

// assertTxnPanicFixBaselineState verifies the committed baseline is present and
// every modification staged by the aborted transaction is absent. It is used
// both against the live in-memory view and against a reopened database whose
// state is rebuilt from the append-only log.
func assertTxnPanicFixBaselineState(t *testing.T, db *flashdb.FlashDB, stageAfter bool) {
	t.Helper()
	require.NoError(t, db.View(func(tx *flashdb.Tx) error {
		// String: baseline survives; the aborted Set/Delete never happened.
		v, err := tx.Get("str-keep")
		assert.NoError(t, err)
		assert.Equal(t, "str-ok", v)

		_, err = tx.Get("str-doomed")
		assert.ErrorIs(t, err, flashdb.ErrInvalidKey)

		// Hash: original field survives; staged field add / field delete undone.
		assert.Equal(t, "hash-v1", tx.HGet("hash-keep", "field-1"))
		assert.Empty(t, tx.HGet("hash-keep", "field-2"))

		// Set: original member survives; staged add / remove undone.
		assert.True(t, tx.SIsMember("set-keep", "member-1"))
		assert.False(t, tx.SIsMember("set-keep", "member-2"))

		// ZSet: original member/score survives; staged add/remove undone.
		ok, score := tx.ZScore("zset-keep", "member-1")
		assert.True(t, ok)
		assert.Equal(t, 1.0, score)
		if ok, _ := tx.ZScore("zset-keep", "member-2"); ok {
			t.Fatal("aborted zset member-2 is visible")
		}

		if stageAfter {
			v, err := tx.Get("str-after")
			assert.NoError(t, err)
			assert.Equal(t, "after-ok", v)
		}
		return nil
	}))
}

// TestTxnPanicFix_WritablePanicRollsBackMemoryAndLog is the core regression:
// when an Update callback panics after staging writes across all store types,
// the caller recovers the original panic, the transaction's changes are absent
// from the in-memory view, and they are also absent after reopening the log.
// Subsequent transactions keep working, proving the write lock is released.
func TestTxnPanicFix_WritablePanicRollsBackMemoryAndLog(t *testing.T) {
	db := openTxnPanicFixDB(t, txnPanicFixDir)
	defer db.Close()
	defer os.RemoveAll(txnPanicFixDir)

	seedTxnPanicFixBaseline(t, db)

	recovered := recoverPanicValue(func() {
		_ = db.Update(func(tx *flashdb.Tx) error {
			// Stage modifications spanning every data type, including mutating
			// the baseline keys (a delete / remove / overwrite).
			if err := tx.Set("str-doomed", "doomed-value"); err != nil {
				return err
			}
			if err := tx.Delete("str-keep"); err != nil {
				return err
			}
			if _, err := tx.HSet("hash-keep", "field-2", "hash-v2"); err != nil {
				return err
			}
			if _, err := tx.HDel("hash-keep", "field-1"); err != nil {
				return err
			}
			if err := tx.SAdd("set-keep", "member-2"); err != nil {
				return err
			}
			if _, err := tx.SRem("set-keep", "member-1"); err != nil {
				return err
			}
			if err := tx.ZAdd("zset-keep", 2.0, "member-2"); err != nil {
				return err
			}
			if _, err := tx.ZRem("zset-keep", "member-1"); err != nil {
				return err
			}
			// Business exception exits the callback abnormally.
			panic(errTxnPanicFixBoom)
		})
	})

	// The original exception must reach the caller's recover unchanged.
	if recovered != errTxnPanicFixBoom {
		t.Fatalf("expected original panic %v, got %v", errTxnPanicFixBoom, recovered)
	}

	// In-memory view must reflect only the last committed transaction.
	assertTxnPanicFixBaselineState(t, db, false)

	// The aborted exit must not hold the write lock: a later Update commits.
	require.NoError(t, db.Update(func(tx *flashdb.Tx) error {
		return tx.Set("str-after", "after-ok")
	}))
	assertTxnPanicFixBaselineState(t, db, true)

	// Close and reopen: log replay must not resurrect the aborted transaction.
	require.NoError(t, db.Close())
	db2 := reopenTxnPanicFixDB(t, txnPanicFixDir)
	defer db2.Close()

	assertTxnPanicFixBaselineState(t, db2, true)
}

// TestTxnPanicFix_PanicValuePropagatedVerbatim checks that non-error panic
// values (strings, integers, ...) are re-raised with the same value.
func TestTxnPanicFix_PanicValuePropagatedVerbatim(t *testing.T) {
	db := openTxnPanicFixDB(t, txnPanicFixDir+"_value")
	defer db.Close()
	defer os.RemoveAll(txnPanicFixDir + "_value")

	cases := []interface{}{"business string panic", 42, []string{"a", "b"}}
	for _, want := range cases {
		got := recoverPanicValue(func() {
			_ = db.Update(func(tx *flashdb.Tx) error {
				_ = tx.Set("k-"+"x", "v")
				panic(want)
			})
		})
		assert.Equal(t, want, got, "panic value %#v should propagate unchanged", want)
	}

	// None of the panicked transactions may have committed.
	require.NoError(t, db.View(func(tx *flashdb.Tx) error {
		for _, k := range []string{"k-x"} {
			if _, err := tx.Get(k); !errors.Is(err, flashdb.ErrInvalidKey) {
				t.Fatalf("key %s should not exist after panics, err=%v", k, err)
			}
		}
		return nil
	}))
}

// TestTxnPanicFix_ViewPanicReleasesReadLock verifies the read-only managed
// path also aborts cleanly and releases its RLock, so a following writable
// transaction is not blocked.
func TestTxnPanicFix_ViewPanicReleasesReadLock(t *testing.T) {
	dir := txnPanicFixDir + "_view"
	db := openTxnPanicFixDB(t, dir)
	defer db.Close()
	defer os.RemoveAll(dir)

	seedTxnPanicFixBaseline(t, db)

	recovered := recoverPanicValue(func() {
		_ = db.View(func(tx *flashdb.Tx) error {
			if v, err := tx.Get("str-keep"); err != nil || v != "str-ok" {
				t.Fatalf("unexpected baseline read: v=%q err=%v", v, err)
			}
			panic("view callback boom")
		})
	})
	assert.Equal(t, "view callback boom", recovered)

	// A writable transaction must acquire the lock promptly.
	done := make(chan error, 1)
	go func() {
		done <- db.Update(func(tx *flashdb.Tx) error {
			return tx.Set("str-after", "after-ok")
		})
	}()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("subsequent Update blocked after a panicking View: read lock not released")
	}

	assertTxnPanicFixBaselineState(t, db, true)
}

// TestTxnPanicFix_ReturnedErrorStillRollsBack pins the established managed
// semantics: an explicit non-nil error from the callback rolls the transaction
// back and is returned to the caller, while earlier committed data stays.
func TestTxnPanicFix_ReturnedErrorStillRollsBack(t *testing.T) {
	dir := txnPanicFixDir + "_err"
	db := openTxnPanicFixDB(t, dir)
	defer db.Close()
	defer os.RemoveAll(dir)

	seedTxnPanicFixBaseline(t, db)

	callbackErr := errors.New("explicit callback failure")
	err := db.Update(func(tx *flashdb.Tx) error {
		if err := tx.Set("str-temp", "temp"); err != nil {
			return err
		}
		if err := tx.Delete("str-keep"); err != nil {
			return err
		}
		return callbackErr
	})
	require.ErrorIs(t, err, callbackErr)

	assertTxnPanicFixBaselineState(t, db, false)

	// The failed rollback must leave the database usable.
	require.NoError(t, db.Update(func(tx *flashdb.Tx) error {
		return tx.Set("str-after", "after-ok")
	}))
	assertTxnPanicFixBaselineState(t, db, true)
}

// TestTxnPanicFix_NormalReturnStillCommits pins the happy-path semantics:
// a nil-returning callback commits and the data survives reopening.
func TestTxnPanicFix_NormalReturnStillCommits(t *testing.T) {
	dir := txnPanicFixDir + "_ok"
	db := openTxnPanicFixDB(t, dir)
	defer db.Close()
	defer os.RemoveAll(dir)

	require.NoError(t, db.Update(func(tx *flashdb.Tx) error {
		return tx.Set("committed", "yes")
	}))

	require.NoError(t, db.Close())
	db2 := reopenTxnPanicFixDB(t, dir)
	defer db2.Close()

	require.NoError(t, db2.View(func(tx *flashdb.Tx) error {
		v, err := tx.Get("committed")
		assert.NoError(t, err)
		assert.Equal(t, "yes", v)
		return nil
	}))
}

// TestTxnPanicFix_RemoveAndMoveBufferedCommit verifies that the write methods
// which used to mutate stores immediately (ZRem, SMove) now take effect only
// on commit, and that their effects are replayed from the log after reopen.
func TestTxnPanicFix_RemoveAndMoveBufferedCommit(t *testing.T) {
	dir := txnPanicFixDir + "_removemove"
	db := openTxnPanicFixDB(t, dir)
	defer db.Close()
	defer os.RemoveAll(dir)

	require.NoError(t, db.Update(func(tx *flashdb.Tx) error {
		if err := tx.SAdd("set-src", "move-me", "stay"); err != nil {
			return err
		}
		if err := tx.ZAdd("zset-key", 1.5, "remove-me"); err != nil {
			return err
		}
		if err := tx.ZAdd("zset-key", 2.5, "keep-me"); err != nil {
			return err
		}
		return nil
	}))

	require.NoError(t, db.Update(func(tx *flashdb.Tx) error {
		removed, err := tx.ZRem("zset-key", "remove-me")
		assert.NoError(t, err)
		assert.True(t, removed)
		// Removing a missing member reports false and stages nothing.
		removed, err = tx.ZRem("zset-key", "missing")
		assert.NoError(t, err)
		assert.False(t, removed)

		assert.NoError(t, tx.SMove("set-src", "set-dst", "move-me"))
		// Moving a non-existent member is a no-op success.
		assert.NoError(t, tx.SMove("set-src", "set-dst", "ghost"))
		return nil
	}))

	checkRemoveMoveState := func(t *testing.T, db *flashdb.FlashDB) {
		t.Helper()
		require.NoError(t, db.View(func(tx *flashdb.Tx) error {
			if ok, score := tx.ZScore("zset-key", "remove-me"); ok {
				t.Fatalf("ZRem did not take effect after commit, score=%v", score)
			}
			ok, score := tx.ZScore("zset-key", "keep-me")
			assert.True(t, ok)
			assert.Equal(t, 2.5, score)

			assert.False(t, tx.SIsMember("set-src", "move-me"))
			assert.True(t, tx.SIsMember("set-src", "stay"))
			assert.True(t, tx.SIsMember("set-dst", "move-me"))
			assert.False(t, tx.SIsMember("set-dst", "ghost"))
			return nil
		}))
	}
	checkRemoveMoveState(t, db)

	require.NoError(t, db.Close())
	db2 := reopenTxnPanicFixDB(t, dir)
	defer db2.Close()
	checkRemoveMoveState(t, db2)
}

// TestTxnPanicFix_RemoveAndMovePanicRollback verifies the immediate-effect
// methods are also atomic under panic: a panicking ZRem/SMove must leave the
// live stores unchanged and must not reach the log.
func TestTxnPanicFix_RemoveAndMovePanicRollback(t *testing.T) {
	dir := txnPanicFixDir + "_rm_panic"
	db := openTxnPanicFixDB(t, dir)
	defer db.Close()
	defer os.RemoveAll(dir)

	require.NoError(t, db.Update(func(tx *flashdb.Tx) error {
		return tx.SAdd("set-src", "move-me")
	}))
	require.NoError(t, db.Update(func(tx *flashdb.Tx) error {
		return tx.ZAdd("zset-key", 1.5, "remove-me")
	}))

	recovered := recoverPanicValue(func() {
		_ = db.Update(func(tx *flashdb.Tx) error {
			if _, err := tx.ZRem("zset-key", "remove-me"); err != nil {
				return err
			}
			if err := tx.SMove("set-src", "set-dst", "move-me"); err != nil {
				return err
			}
			panic(errTxnPanicFixBoom)
		})
	})
	if recovered != errTxnPanicFixBoom {
		t.Fatalf("expected original panic %v, got %v", errTxnPanicFixBoom, recovered)
	}

	check := func(t *testing.T, db *flashdb.FlashDB) {
		t.Helper()
		require.NoError(t, db.View(func(tx *flashdb.Tx) error {
			if ok, score := tx.ZScore("zset-key", "remove-me"); !ok || score != 1.5 {
				t.Fatalf("aborted ZRem mutated zset: ok=%v score=%v", ok, score)
			}
			assert.True(t, tx.SIsMember("set-src", "move-me"))
			assert.False(t, tx.SKeyExists("set-dst"))
			return nil
		}))
	}
	check(t, db)

	require.NoError(t, db.Close())
	db2 := reopenTxnPanicFixDB(t, dir)
	defer db2.Close()
	check(t, db2)
}
