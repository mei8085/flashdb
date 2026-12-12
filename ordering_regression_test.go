package flashdb

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// newOrderTestDB opens a persistent FlashDB in a fresh sub-directory of the
// test's temporary area.
func newOrderTestDB(t *testing.T, name string) (*FlashDB, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	db, err := New(&Config{Path: dir, NoSync: true})
	if err != nil {
		t.Fatalf("open db at %s: %v", dir, err)
	}
	return db, dir
}

func reopenOrderTestDB(t *testing.T, dir string) *FlashDB {
	t.Helper()
	db, err := New(&Config{Path: dir, NoSync: true})
	if err != nil {
		t.Fatalf("reopen db at %s: %v", dir, err)
	}
	return db
}

// TestOrderFix1097_Hash100Sequences verifies that 100 in-transaction
// sequences of hash overwrites and deletes obey the sequence's last operation
// both in the post-commit memory view and after append-only log recovery.
//
// Every sequence starts from content committed in an earlier transaction.
// Half of the sequences end by restoring the pre-existing value (the last
// operation is an overwrite that the old read-based dedup could drop because
// it compared against the committed view), the other half end with a delete.
func TestOrderFix1097_Hash100Sequences(t *testing.T) {
	const sequences = 100

	for seq := 0; seq < sequences; seq++ {
		db, dir := newOrderTestDB(t, fmt.Sprintf("hash-%03d", seq))
		key, field := "k", "f"
		base := fmt.Sprintf("base-%03d", seq)

		// Pre-existing committed content: the ordering rule must not change
		// merely because the field already had a value before the transaction.
		if err := db.Update(func(tx *Tx) error {
			_, err := tx.HSet(key, field, base)
			return err
		}); err != nil {
			t.Fatalf("seq %d seed: %v", seq, err)
		}

		want := base
		err := db.Update(func(tx *Tx) error {
			// Alternating overwrite/delete operations inside ONE transaction.
			for i := 0; i < 10; i++ {
				if (seq+i)%2 == 0 {
					v := fmt.Sprintf("v-%03d-%02d", seq, i)
					if _, err := tx.HSet(key, field, v); err != nil {
						return err
					}
					want = v
				} else {
					if _, err := tx.HDel(key, field); err != nil {
						return err
					}
					want = ""
				}
			}

			// The final operation of the sequence decides the result.
			if seq%2 == 0 {
				if _, err := tx.HSet(key, field, base); err != nil {
					return err
				}
				want = base
			} else {
				if _, err := tx.HDel(key, field); err != nil {
					return err
				}
				want = ""
			}
			return nil
		})
		if err != nil {
			t.Fatalf("seq %d commit: %v", seq, err)
		}

		// Post-commit in-memory view.
		db.View(func(tx *Tx) error {
			got := tx.HGet(key, field)
			assert.Equalf(t, want, got, "seq %d live HGet", seq)
			assert.Equalf(t, want != "", tx.HExists(key, field), "seq %d live HExists", seq)
			return nil
		})

		if err := db.Close(); err != nil {
			t.Fatalf("seq %d close: %v", seq, err)
		}

		// Log recovery must replay the same ordered sequence.
		db2 := reopenOrderTestDB(t, dir)
		db2.View(func(tx *Tx) error {
			got := tx.HGet(key, field)
			assert.Equalf(t, want, got, "seq %d recovered HGet", seq)
			assert.Equalf(t, want != "", tx.HExists(key, field), "seq %d recovered HExists", seq)
			return nil
		})
		if err := db2.Close(); err != nil {
			t.Fatalf("seq %d reopen close: %v", seq, err)
		}
	}
}

// TestOrderFix1097_Set100Sequences mirrors the hash case for set members:
// 100 add/remove sequences starting from a committed member must end with the
// last operation in both the live view and recovered log.
func TestOrderFix1097_Set100Sequences(t *testing.T) {
	const sequences = 100

	for seq := 0; seq < sequences; seq++ {
		db, dir := newOrderTestDB(t, fmt.Sprintf("set-%03d", seq))
		key, member := "k", "m"

		if err := db.Update(func(tx *Tx) error {
			return tx.SAdd(key, member)
		}); err != nil {
			t.Fatalf("seq %d seed: %v", seq, err)
		}

		wantPresent := true
		err := db.Update(func(tx *Tx) error {
			for i := 0; i < 10; i++ {
				if (seq+i)%2 == 0 {
					if err := tx.SAdd(key, member); err != nil {
						return err
					}
					wantPresent = true
				} else {
					if _, err := tx.SRem(key, member); err != nil {
						return err
					}
					wantPresent = false
				}
			}

			if seq%2 == 0 {
				if err := tx.SAdd(key, member); err != nil {
					return err
				}
				wantPresent = true
			} else {
				if _, err := tx.SRem(key, member); err != nil {
					return err
				}
				wantPresent = false
			}
			return nil
		})
		if err != nil {
			t.Fatalf("seq %d commit: %v", seq, err)
		}

		db.View(func(tx *Tx) error {
			assert.Equalf(t, wantPresent, tx.SIsMember(key, member), "seq %d live SIsMember", seq)
			assert.Equalf(t, wantPresent, tx.SKeyExists(key) && tx.SCard(key) > 0, "seq %d live key state", seq)
			return nil
		})

		if err := db.Close(); err != nil {
			t.Fatalf("seq %d close: %v", seq, err)
		}

		db2 := reopenOrderTestDB(t, dir)
		db2.View(func(tx *Tx) error {
			assert.Equalf(t, wantPresent, tx.SIsMember(key, member), "seq %d recovered SIsMember", seq)
			assert.Equalf(t, wantPresent, tx.SKeyExists(key) && tx.SCard(key) > 0, "seq %d recovered key state", seq)
			return nil
		})
		if err := db2.Close(); err != nil {
			t.Fatalf("seq %d reopen close: %v", seq, err)
		}
	}
}

// TestOrderFix1097_MultiFieldAndMembers checks several fields/members on the
// same key inside one transaction, where different elements undergo different
// overwrite/delete sequences.
func TestOrderFix1097_MultiFieldAndMembers(t *testing.T) {
	db, dir := newOrderTestDB(t, "multi")

	err := db.Update(func(tx *Tx) error {
		// Hash: f0 ends on a restored baseline, f1 ends deleted, f2 is
		// overwritten several times and ends on the newest value.
		if _, e := tx.HSet("h", "f0", "base0"); e != nil {
			return e
		}
		if _, e := tx.HSet("h", "f1", "base1"); e != nil {
			return e
		}
		if _, e := tx.HSet("h", "f2", "base2"); e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	err = db.Update(func(tx *Tx) error {
		if _, e := tx.HDel("h", "f0"); e != nil {
			return e
		}
		if _, e := tx.HSet("h", "f0", "base0"); e != nil {
			return e
		}

		if _, e := tx.HSet("h", "f1", "changed"); e != nil {
			return e
		}
		if _, e := tx.HDel("h", "f1"); e != nil {
			return e
		}

		if _, e := tx.HSet("h", "f2", "a"); e != nil {
			return e
		}
		if _, e := tx.HSet("h", "f2", "b"); e != nil {
			return e
		}
		if _, e := tx.HDel("h", "f2"); e != nil {
			return e
		}
		if _, e := tx.HSet("h", "f2", "final"); e != nil {
			return e
		}

		// Set: m0 removed then re-added (baseline member), m1 added then
		// removed, m2 added repeatedly ending present.
		if e := tx.SAdd("s", "m0", "m1", "m2"); e != nil {
			return e
		}
		if _, e := tx.SRem("s", "m0", "m1"); e != nil {
			return e
		}
		if e := tx.SAdd("s", "m0"); e != nil {
			return e
		}
		if e := tx.SAdd("s", "m2"); e != nil {
			return e
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	db.View(func(tx *Tx) error {
		assert.Equal(t, "base0", tx.HGet("h", "f0"))
		assert.Empty(t, tx.HGet("h", "f1"))
		assert.Equal(t, "final", tx.HGet("h", "f2"))
		assert.Equal(t, 2, tx.HLen("h"))

		assert.True(t, tx.SIsMember("s", "m0"))
		assert.False(t, tx.SIsMember("s", "m1"))
		assert.True(t, tx.SIsMember("s", "m2"))
		assert.Equal(t, 2, tx.SCard("s"))
		return nil
	})

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db2 := reopenOrderTestDB(t, dir)
	defer db2.Close()
	db2.View(func(tx *Tx) error {
		assert.Equal(t, "base0", tx.HGet("h", "f0"))
		assert.Empty(t, tx.HGet("h", "f1"))
		assert.Equal(t, "final", tx.HGet("h", "f2"))
		assert.Equal(t, 2, tx.HLen("h"))

		assert.True(t, tx.SIsMember("s", "m0"))
		assert.False(t, tx.SIsMember("s", "m1"))
		assert.True(t, tx.SIsMember("s", "m2"))
		assert.Equal(t, 2, tx.SCard("s"))
		return nil
	})
}

// TestOrderFix1097_StringOrderingGuard ensures the existing string write
// ordering (every Set/Delete is an ordered record, last write wins) keeps
// working after the hash/set fix, including a final write that matches the
// value committed before the transaction.
func TestOrderFix1097_StringOrderingGuard(t *testing.T) {
	for _, finalDelete := range []bool{false, true} {
		name := "str-restore"
		if finalDelete {
			name = "str-delete"
		}
		db, dir := newOrderTestDB(t, name)

		if err := db.Update(func(tx *Tx) error {
			return tx.Set("k", "base")
		}); err != nil {
			t.Fatal(err)
		}

		if err := db.Update(func(tx *Tx) error {
			if err := tx.Set("k", "one"); err != nil {
				return err
			}
			if err := tx.Delete("k"); err != nil {
				return err
			}
			if finalDelete {
				if err := tx.Set("k", "two"); err != nil {
					return err
				}
				return tx.Delete("k")
			}
			return tx.Set("k", "base")
		}); err != nil {
			t.Fatal(err)
		}

		db.View(func(tx *Tx) error {
			val, err := tx.Get("k")
			if finalDelete {
				assert.ErrorIs(t, err, ErrInvalidKey)
				assert.Empty(t, val)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, "base", val)
			}
			return nil
		})

		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		db2 := reopenOrderTestDB(t, dir)
		db2.View(func(tx *Tx) error {
			val, err := tx.Get("k")
			if finalDelete {
				assert.ErrorIs(t, err, ErrInvalidKey)
				assert.Empty(t, val)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, "base", val)
			}
			return nil
		})
		if err := db2.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
