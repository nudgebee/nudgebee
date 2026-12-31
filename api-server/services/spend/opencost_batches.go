package spend

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"nudgebee/services/common"

	"nudgebee/services/config"
	"nudgebee/services/security"
)

// opencostIngestBatch is how many pod allocations go to the collector per POST.
//
// A cluster that runs CI on Kubernetes can start 100k+ pods a day, one
// allocation each. Sent in one POST that is a 100MB+ JSON body, which the
// collector parses whole into Python objects several times its size. 2,000
// allocations is a few MB per request.
var opencostIngestBatch = 2000

// allocationVisitor receives one allocation of an OpenCost response: the index
// of the set it belongs to, its name, and its JSON.
type allocationVisitor func(set int, name string, alloc json.RawMessage) error

// streamAllocation fetches one aggregation level from cost-server and hands each
// allocation to visit as it is read, so the response is never held whole.
// Returns how many allocations it visited.
func streamAllocation(ctx *security.RequestContext, client *http.Client, accountId, window, step, aggregate string, visit allocationVisitor) (int, error) {
	q := url.Values{}
	q.Set("window", window)
	if step != "" {
		q.Set("step", step)
	}
	q.Set("aggregate", aggregate)
	req, err := http.NewRequestWithContext(ctx.GetContext(), http.MethodGet, config.Config.CostServerUrl+"/allocation/compute?"+q.Encode(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Scope-OrgID", accountId)
	req.Header.Set(config.Config.ServiceApiServerTokenHeader, config.Config.ServiceApiServerToken)
	resp, err := client.Do(req)
	if err != nil {
		return 0, common.PeerTransportError(ctx.GetContext(), "cloud collector", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, common.PeerResponseError(ctx.GetContext(), "cloud collector", resp.StatusCode, body)
	}
	n, err := decodeAllocationResponse(json.NewDecoder(resp.Body), visit)
	if err != nil {
		return n, fmt.Errorf("decode opencost %s: %w", aggregate, err)
	}
	return n, nil
}

// decodeAllocationResponse walks {"code":200,"data":[{name: alloc, ...}, ...]}
// token by token. A non-200 code fails the call wherever the key appears; an
// error response carries no data, so nothing is visited for it either way.
func decodeAllocationResponse(dec *json.Decoder, visit allocationVisitor) (int, error) {
	if err := expectDelim(dec, '{'); err != nil {
		return 0, err
	}
	code, n := 0, 0
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return n, err
		}
		switch key {
		case "code":
			if err := dec.Decode(&code); err != nil {
				return n, err
			}
		case "data":
			if n, err = decodeAllocationSets(dec, visit); err != nil {
				return n, err
			}
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return n, err
			}
		}
	}
	if code != http.StatusOK {
		return n, fmt.Errorf("code %d", code)
	}
	return n, expectDelim(dec, '}')
}

// decodeAllocationSets visits every allocation of a `data` value: an array of
// name→allocation objects, or null for no data.
func decodeAllocationSets(dec *json.Decoder, visit allocationVisitor) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	if tok == nil {
		return 0, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return 0, fmt.Errorf("data: want array, got %v", tok)
	}
	n := 0
	for set := 0; dec.More(); set++ {
		tok, err := dec.Token()
		if err != nil {
			return n, err
		}
		if tok == nil {
			continue
		}
		if d, ok := tok.(json.Delim); !ok || d != '{' {
			return n, fmt.Errorf("data[%d]: want object, got %v", set, tok)
		}
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return n, err
			}
			name, ok := tok.(string)
			if !ok {
				return n, fmt.Errorf("data[%d]: want a key, got %v", set, tok)
			}
			var alloc json.RawMessage
			if err := dec.Decode(&alloc); err != nil {
				return n, err
			}
			if err := visit(set, name, alloc); err != nil {
				return n, err
			}
			n++
		}
		if err := expectDelim(dec, '}'); err != nil {
			return n, err
		}
	}
	return n, expectDelim(dec, ']')
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != want {
		return fmt.Errorf("want %q, got %v", want, tok)
	}
	return nil
}

// forEachAllocation visits the allocations of a `data` value already in memory.
func forEachAllocation(data json.RawMessage, visit allocationVisitor) (int, error) {
	if isEmptyAllocation(data) {
		return 0, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	return decodeAllocationSets(dec, visit)
}

// spendPoster sends a window's allocations to the collector in batches.
//
// The collector moves the account's last-synced time to each POST's end_date
// as soon as it has stored that POST. So every batch but the last is sent with
// end_date = start_date: the collector floors last-synced to midnight
// (k8s-collector controllers/base.py get_agent_last_synced_from_db), which
// keeps it on this window's day, and a failure part-way through replays the
// whole day on the next run instead of skipping the batches that never landed.
// Only the last batch carries the real end_date. To know which batch is last,
// one full batch is always held back until the next one fills or the input ends.
type spendPoster struct {
	start, end int64
	node       json.RawMessage // sent with the first POST
	batchSize  int
	post       func(start, end int64, node, service json.RawMessage) error

	set     int
	filling map[string]json.RawMessage
	held    map[string]json.RawMessage
	posts   int
}

func newSpendPoster(start, end int64, node json.RawMessage, post func(start, end int64, node, service json.RawMessage) error) *spendPoster {
	return &spendPoster{start: start, end: end, node: node, batchSize: opencostIngestBatch, post: post, filling: map[string]json.RawMessage{}}
}

// add is an allocationVisitor. Allocations of different sets never share a
// batch, since a name can repeat across sets.
func (p *spendPoster) add(set int, name string, alloc json.RawMessage) error {
	if set != p.set && len(p.filling) > 0 {
		if err := p.roll(); err != nil {
			return err
		}
	}
	p.set = set
	p.filling[name] = alloc
	if len(p.filling) >= p.batchSize {
		return p.roll()
	}
	return nil
}

// roll sends the batch held back so far, then holds back the one just filled.
func (p *spendPoster) roll() error {
	if p.held != nil {
		if err := p.send(p.held, false); err != nil {
			return err
		}
	}
	p.held, p.filling = p.filling, map[string]json.RawMessage{}
	return nil
}

// finish sends what is left, the last POST carrying the real end_date. Reports
// whether anything was stored.
func (p *spendPoster) finish() (bool, error) {
	if len(p.filling) > 0 {
		if err := p.roll(); err != nil {
			return false, err
		}
	}
	switch {
	case p.held != nil:
		return true, p.send(p.held, true)
	case !isEmptyAllocation(p.node):
		return true, p.send(nil, true)
	default:
		return false, nil
	}
}

func (p *spendPoster) send(batch map[string]json.RawMessage, final bool) error {
	service := json.RawMessage("[]")
	if batch != nil {
		raw, err := json.Marshal([]map[string]json.RawMessage{batch})
		if err != nil {
			return err
		}
		service = raw
	}
	node := json.RawMessage("[]")
	if p.posts == 0 && !isEmptyAllocation(p.node) {
		node = p.node
	}
	end := p.start
	if final {
		end = p.end
	}
	p.posts++
	if err := p.post(p.start, end, node, service); err != nil {
		return fmt.Errorf("batch %d: %w", p.posts, err)
	}
	return nil
}
