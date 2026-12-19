package diagnostics

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"time"
)

type QueueStat struct {
	Name           string `json:"name"`
	Vhost          string `json:"vhost"`
	Messages       int64  `json:"messages"`
	Ready          int64  `json:"messages_ready"`
	Unacknowledged int64  `json:"messages_unacknowledged"`
	Consumers      int64  `json:"consumers"`
	State          string `json:"state"`
}

type BrokerNode struct {
	Name          string `json:"name"`
	Running       bool   `json:"running"`
	MemAlarm      bool   `json:"mem_alarm"`
	DiskFreeAlarm bool   `json:"disk_free_alarm"`
	MemUsed       int64  `json:"mem_used"`
	MemLimit      int64  `json:"mem_limit"`
	DiskFree      int64  `json:"disk_free"`
}

type BrokerSection struct {
	Version string       `json:"version"`
	Nodes   []BrokerNode `json:"nodes"`
	// Queues sorted by depth, deepest first. A queue with messages and no
	// consumers is the usual cause of "nothing is being processed".
	Queues []QueueStat `json:"queues"`
}

type brokerClient struct {
	baseURL  string
	user     string
	password string
	http     *http.Client
}

func newBrokerClient(host string, port int, user, password string) *brokerClient {
	return &brokerClient{
		baseURL:  "http://" + net.JoinHostPort(host, strconv.Itoa(port)),
		user:     user,
		password: password,
		http:     &http.Client{Timeout: 20 * time.Second},
	}
}

func (b *brokerClient) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(b.user, b.password)
	resp, err := b.http.Do(req)
	if err != nil {
		return fmt.Errorf("management API unavailable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("management API %s returned %d: %s", path, resp.StatusCode, Redact(string(body)))
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

func collectBroker(ctx context.Context, b *brokerClient, maxQueues int) (*BrokerSection, error) {
	out := &BrokerSection{Nodes: []BrokerNode{}, Queues: []QueueStat{}}

	var overview struct {
		Version string `json:"rabbitmq_version"`
	}
	if err := b.get(ctx, "/api/overview", &overview); err != nil {
		return nil, err
	}
	out.Version = overview.Version

	if err := b.get(ctx, "/api/nodes?columns=name,running,mem_alarm,disk_free_alarm,mem_used,mem_limit,disk_free", &out.Nodes); err != nil {
		return nil, err
	}
	if err := b.get(ctx, "/api/queues?columns=name,vhost,messages,messages_ready,messages_unacknowledged,consumers,state", &out.Queues); err != nil {
		return nil, err
	}
	sort.Slice(out.Queues, func(i, j int) bool { return out.Queues[i].Messages > out.Queues[j].Messages })
	if len(out.Queues) > maxQueues {
		out.Queues = out.Queues[:maxQueues]
	}
	return out, nil
}
