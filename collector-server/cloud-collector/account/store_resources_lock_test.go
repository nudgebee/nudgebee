package account

import (
	"testing"
	"time"
)

// TestLockStoreResourcesIsPerAccount proves a slow save for one account does
// not hold up another account's save, while two saves for the same account
// still run one at a time.
func TestLockStoreResourcesIsPerAccount(t *testing.T) {
	unlockA := lockStoreResources("acct-a")

	otherAccount := make(chan struct{})
	go func() {
		unlock := lockStoreResources("acct-b")
		unlock()
		close(otherAccount)
	}()
	select {
	case <-otherAccount:
	case <-time.After(2 * time.Second):
		t.Fatal("a different account waited on acct-a's lock")
	}

	sameAccount := make(chan struct{})
	go func() {
		unlock := lockStoreResources("acct-a")
		unlock()
		close(sameAccount)
	}()
	select {
	case <-sameAccount:
		t.Fatal("a second save for acct-a ran while the first still held the lock")
	case <-time.After(100 * time.Millisecond):
	}

	unlockA()
	select {
	case <-sameAccount:
	case <-time.After(2 * time.Second):
		t.Fatal("acct-a's second save never got the lock after the first released it")
	}
}
