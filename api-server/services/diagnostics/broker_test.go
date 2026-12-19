package diagnostics

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestCollectBroker(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "user" || p != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/overview":
			_, _ = w.Write([]byte(`{"rabbitmq_version":"4.2.9"}`))
		case "/api/nodes":
			_, _ = w.Write([]byte(`[{"name":"rabbit@n1","running":true,"mem_alarm":false,"disk_free_alarm":true}]`))
		case "/api/queues":
			_, _ = w.Write([]byte(`[{"name":"a","messages":1,"consumers":1},{"name":"b","messages":900,"consumers":0},{"name":"c","messages":5}]`))
		}
	}))
	defer srv.Close()
	host, portStr, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	port, _ := strconv.Atoi(portStr)

	got, err := collectBroker(context.Background(), newBrokerClient(host, port, "user", "pw"), 2)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != "4.2.9" || !got.Nodes[0].DiskFreeAlarm {
		t.Errorf("got %+v", got)
	}
	if len(got.Queues) != 2 || got.Queues[0].Name != "b" || got.Queues[1].Name != "c" {
		t.Errorf("queues = %+v", got.Queues)
	}

	if _, err := collectBroker(context.Background(), newBrokerClient(host, port, "user", "wrong"), 2); err == nil ||
		!strings.Contains(err.Error(), "401") {
		t.Errorf("want 401 error, got %v", err)
	}
}
