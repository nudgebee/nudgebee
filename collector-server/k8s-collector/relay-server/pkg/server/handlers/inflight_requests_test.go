package handlers

import (
	"sync"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

func TestRequestNonce(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"k8s agent", `{"body":{"action_name":"scale"},"relay_nonce":"n-1","relay_signature":"s"}`, "n-1"},
		{"proxy agent", `{"action":"query","nonce":"n-2","signature":"s"}`, "n-2"},
		{"unsigned", `{"body":{"action_name":"get_resource"}}`, ""},
		{"not json", `not json`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := requestNonce([]byte(tc.body)); got != tc.want {
				t.Fatalf("requestNonce = %q; want %q", got, tc.want)
			}
		})
	}
}

// A redelivered copy of a request still waiting on the agent is a duplicate;
// the first copy is not, and once it settles a later copy is not either.
func TestInFlightRequestsSpotsTheRedeliveredCopy(t *testing.T) {
	f := newInFlightRequests()

	first, endFirst := f.begin("n-1")
	if first {
		t.Fatal("the first copy was reported as a duplicate")
	}
	again, endAgain := f.begin("n-1")
	if !again {
		t.Fatal("a copy of an in-flight request was not reported as a duplicate")
	}
	other, endOther := f.begin("n-2")
	if other {
		t.Fatal("a different request was reported as a duplicate")
	}

	// The duplicate settling must not clear the first copy's entry.
	endAgain()
	if dup, end := f.begin("n-1"); !dup {
		t.Fatal("the first copy stopped counting as in flight when its duplicate settled")
	} else {
		end()
	}

	endFirst()
	endOther()
	if dup, end := f.begin("n-1"); dup {
		t.Fatal("a request was still in flight after every copy settled")
	} else {
		end()
	}
	if len(f.m) != 0 {
		t.Fatalf("entries left after every copy settled: %v", f.m)
	}
}

func TestInFlightRequestsEndIsIdempotent(t *testing.T) {
	f := newInFlightRequests()
	_, endFirst := f.begin("n-1")
	_, endSecond := f.begin("n-1")
	endSecond()
	endSecond() // a second call must not settle the first copy too
	if dup, end := f.begin("n-1"); !dup {
		t.Fatal("ending one copy twice settled the other copy")
	} else {
		end()
	}
	endFirst()
}

func TestInFlightRequestsIgnoresUnsignedRequests(t *testing.T) {
	f := newInFlightRequests()
	_, end := f.begin("")
	defer end()
	if dup, end2 := f.begin(""); dup {
		t.Fatal("unsigned requests have no nonce and must never count as duplicates")
	} else {
		end2()
	}
	if len(f.m) != 0 {
		t.Fatalf("an unsigned request was tracked: %v", f.m)
	}
}

func TestInFlightRequestsIsSafeForConcurrentSessions(t *testing.T) {
	f := newInFlightRequests()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, end := f.begin("n-1")
			end()
		}()
	}
	wg.Wait()
	if len(f.m) != 0 {
		t.Fatalf("entries left after concurrent copies settled: %v", f.m)
	}
}

func TestClaimSkipsOnlyARedeliveredCopyStillInFlight(t *testing.T) {
	signed := []byte(`{"body":{"action_name":"scale"},"relay_nonce":"n-1"}`)
	f := newInFlightRequests()

	skip, endFirst := f.claim(amqp.Delivery{Body: signed})
	if skip {
		t.Fatal("skipped the first delivery")
	}
	if skip, end := f.claim(amqp.Delivery{Body: signed, Redelivered: true}); !skip {
		t.Fatal("forwarded a redelivered copy while the first was still waiting on the agent")
	} else {
		end()
	}
	// The same nonce without the redelivered flag is not a broker redelivery.
	if skip, end := f.claim(amqp.Delivery{Body: signed}); skip {
		t.Fatal("skipped a delivery the broker did not mark redelivered")
	} else {
		end()
	}

	endFirst()
	// Once the first copy has settled, a redelivery has nobody to answer for it
	// here and is forwarded as before.
	if skip, end := f.claim(amqp.Delivery{Body: signed, Redelivered: true}); skip {
		t.Fatal("skipped a redelivery after the first copy settled")
	} else {
		end()
	}
	// Unsigned requests carry no nonce and are never skipped.
	if skip, end := f.claim(amqp.Delivery{Body: []byte(`{"body":{}}`), Redelivered: true}); skip {
		t.Fatal("skipped an unsigned redelivery")
	} else {
		end()
	}
}
