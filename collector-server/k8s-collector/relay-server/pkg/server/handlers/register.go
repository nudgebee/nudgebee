package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"nudgebee/relay-server/pkg/audit"
	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/db"
	"nudgebee/relay-server/pkg/models"
	"nudgebee/relay-server/pkg/mq"
	"nudgebee/relay-server/pkg/server/health"
	"nudgebee/relay-server/pkg/server/metrics"
	"nudgebee/relay-server/pkg/server/middleware"
	"nudgebee/relay-server/pkg/signing"
	"nudgebee/relay-server/pkg/utils"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(_ *http.Request) bool { return true },
}

// errWSClosed ends a register session when the agent's websocket closes.
//
// It has to be an error, not nil. errgroup cancels the session's context only
// when a goroutine returns an error, and nothing else stops the writer, the
// pinger and the queue consumers. A reader that returned nil on close left them
// running against a dead socket whenever the agent dropped without a close frame
// (code 1006, which SetCloseHandler never sees): the session — still consuming
// the agent's request queue, and still CONNECTED — lived until some later write
// happened to fail, anywhere from seconds to 20+ minutes.
var errWSClosed = errors.New("ws closed")

// sessionEndedCleanly reports whether eg.Wait's result is a normal end of
// session — the agent closing its websocket, or the session being cancelled —
// rather than a failure worth logging as one.
func sessionEndedCleanly(err error) bool {
	return err == nil || errors.Is(err, context.Canceled) || errors.Is(err, errWSClosed)
}

// sessionQueueNames lists the request queues a register session consumes, the
// agent's own queue first. See the call site in RegisterHandler.
func sessionQueueNames(accountID, agentType, agentID string) []string {
	own := mq.RelayAgentQueueName(accountID, agentType, agentID)
	shared := mq.RelayQueueName(accountID, agentType)
	if own == shared {
		return []string{shared}
	}
	return []string{own, shared}
}

// oversizedMessage describes an agent message that was over the read limit
// and discarded. RequestID is empty when it could not be recovered.
type oversizedMessage struct {
	RequestID string
	Size      int64
}

// oversizedTailBytes is how much of the end of an oversized message is kept
// while it is discarded, to find a request_id the agent wrote after the
// payload.
const oversizedTailBytes = 4 << 10

// envelopeRequestIDAtEnd matches a request_id followed only by scalar fields
// and the envelope's closing brace — the order a Go map marshals to puts
// status_code after it — so an id nested in the payload, which is followed by
// more than one closing bracket, is never mistaken for it.
var envelopeRequestIDAtEnd = regexp.MustCompile(`"request_id"\s*:\s*"([^"\\]*)"(?:\s*,\s*"\w+"\s*:\s*(?:"[^"\\]*"|-?[\d.eE+-]+|true|false|null))*\s*}\s*$`)

// readAgentMessage reads one websocket message, holding at most limit bytes.
//
// A message over limit is read to its end and thrown away, and returned as an
// oversizedMessage rather than an error, so the session keeps running. That is
// why this does not use the connection's SetReadLimit: gorilla answers a
// message over that limit by closing the connection, which fails every other
// request in flight to the agent, not just the one with the huge reply.
//
// onProgress, if set, runs each time part of the message arrives. The caller
// uses it to push the read deadline out, so the deadline bounds silence on
// the socket rather than how long a large message takes to arrive.
func readAgentMessage(ws *websocket.Conn, limit int64, onProgress func()) ([]byte, *oversizedMessage, error) {
	_, r, err := ws.NextReader()
	if err != nil {
		return nil, nil, err
	}
	if onProgress != nil {
		r = progressReader{r: r, onProgress: onProgress}
	}
	head, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(head)) <= limit {
		return head, nil, nil
	}
	tail := &tailWriter{max: oversizedTailBytes}
	rest, err := io.Copy(tail, r)
	if err != nil {
		return nil, nil, err
	}
	// request_id normally precedes the payload, where gjson finds it in the
	// truncated head; otherwise it may be the envelope's last field.
	id := gjson.GetBytes(head, "request_id").String()
	if id == "" {
		if m := envelopeRequestIDAtEnd.FindSubmatch(tail.buf); m != nil {
			id = string(m[1])
		}
	}
	return nil, &oversizedMessage{RequestID: id, Size: int64(len(head)) + rest}, nil
}

// progressReader calls onProgress after every read that returned data.
type progressReader struct {
	r          io.Reader
	onProgress func()
}

func (p progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.onProgress()
	}
	return n, err
}

// legacyReadTimeout is the read timeout for agents older than 0.1.0, and for
// every session until its greeting says which agent it is. Those agents' ping
// handling is not known to keep up with a short timeout, so they keep the
// value the relay always had.
const legacyReadTimeout = 40 * time.Second

// readTimeoutFor picks the read timeout for a session from the agent version
// its greeting reported. 0.1.0 and later (the Go k8s agent, and every proxy
// agent) answer pings from their own reader goroutine while requests run, so
// they get the configured timeout.
func readTimeoutFor(agentType, version string, configured time.Duration) time.Duration {
	if agentType == db.AgentTypeProxy {
		return configured
	}
	v := strings.TrimPrefix(strings.TrimSpace(version), "v")
	if v == "" || strings.HasPrefix(v, "0.0.") {
		return legacyReadTimeout
	}
	return configured
}

// oversizedReply is the reply handed to the request whose agent reply was
// over the limit, in the AgentResponse shape callers already treat as a
// failure (see the "agent connection lost" reply below).
func oversizedReply(m *oversizedMessage, limit int64) []byte {
	reply, _ := json.Marshal(models.AgentResponse{
		StatusCode: http.StatusRequestEntityTooLarge,
		Action:     "error",
		RequestID:  m.RequestID,
		Data: fmt.Sprintf("agent reply was %.1f MiB, over the relay's %.1f MiB message limit, so it was discarded; ask for less data (a narrower query, a filter or a limit)",
			float64(m.Size)/(1<<20), float64(limit)/(1<<20)),
	})
	return reply
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	buf []byte
	max int
}

func (t *tailWriter) Write(p []byte) (int, error) {
	n := len(p)
	if n >= t.max {
		t.buf = append(t.buf[:0], p[n-t.max:]...)
		return n, nil
	}
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		copy(t.buf, t.buf[over:])
		t.buf = t.buf[:t.max]
	}
	return n, nil
}

// RegisterHandler sets up a /register WebSocket that forwards RPCs to RabbitMQ in parallel,
// and properly handles shutdown and channel-reconnect without hitting "channel not open" errors.
// relaySessionHeartbeatInterval is how often a live websocket session
// records that it is still alive (connection_status.relayLastSeenAt).
//
// It MUST stay well under api-server's agentConnectThresholdMinutes (30m,
// services/account/agent_service.go), which retires agents that have not been
// heard from in that window. Three heartbeats of headroom means a couple of
// failed writes cannot retire a healthy agent. TestHeartbeatFitsCronThreshold
// pins the relationship.
const relaySessionHeartbeatInterval = 10 * time.Minute

// deliverReplyLocally hands reply to a caller waiting inside this process.
//
// It reports whether a caller took the reply, and separately whether the
// request was raised by this process at all. Those differ when the local caller
// has already timed out, and the distinction matters: the reply is then owed to
// nobody, because the request named us as its publisher and correlation IDs are
// unique per publisher, not globally — a caller may supply its own request_id,
// and the RPC client refuses only a duplicate within this process. Republishing such a reply
// would send it to our own reply queue for our own consumer to discard.
//
// That per-publisher scoping is also why the handover is only attempted when
// the header names this process: matching a correlation ID raised on another
// replica could wake an unrelated request with someone else's payload.
func deliverReplyLocally(rpcClient mq.RPCClient, d amqp.Delivery, reply []byte) (delivered, isLocal bool) {
	if rpcClient == nil {
		return false, false
	}
	instance, _ := d.Headers[mq.HeaderRelayInstance].(string)
	if instance == "" || instance != rpcClient.InstanceID() {
		return false, false
	}
	return rpcClient.DeliverLocal(d.CorrelationId, reply), true
}

func RegisterHandler(
	store db.AgentStore,
	connMgr *mq.ConnectionManager,
	topo *mq.Topology,
	cfg *config.Config,
	exchange string,
	signer *signing.Signer,
	rpcClient mq.RPCClient,
	healthTracker *health.Tracker,
	cacheInvalidator mq.LLMCacheInvalidator,
	roottracer *trace.Tracer,
	rootmeter *metric.Meter,
	rootLogger *slog.Logger,
) gin.HandlerFunc {
	// Built once and shared across sessions. nil when audit isn't configured
	// (SERVICE_API_SERVER_URL / ACTION_API_SERVER_TOKEN unset) — Emit is a no-op.
	auditClient := audit.NewClient(cfg.Audit.APIServerURL, cfg.Audit.ActionToken)
	return func(c *gin.Context) {
		// —— setup context & logger ——
		ctx, cancel := context.WithCancel(c.Request.Context())
		defer cancel()
		logger, _, _ := utils.BuildContextFromPayload(c, roottracer, rootmeter, rootLogger)

		// —— identify queue & instrumentation ——
		accountID := c.GetString("accountID")
		agentType := c.GetString("agentType")
		if agentType == "" {
			agentType = "k8s" // default for backward compatibility
		}

		agentID := c.GetString(middleware.CtxAgentID)

		// sessionQueues are the request queues this session consumes.
		//
		// Proxy agents get their own queue per agent
		// (relay_requests_{acct}_proxy_{agentID}): an account can run several
		// proxy agents with disjoint datasources, and the publish path
		// (NewRequestHandler) routes a request to the agent that owns its
		// datasource. They also keep consuming the legacy shared
		// relay_requests_{acct}_proxy queue, which still carries requests whose
		// owner is unknown (rows written before agent_id existed, account-wide
		// actions like config push and resync) and anything published by a
		// relay replica that predates per-agent queues during a rollout.
		//
		// k8s agents (and any agent whose id is unknown) consume exactly the
		// per-account queue, as before.
		sessionQueues := sessionQueueNames(accountID, agentType, agentID)
		sharedQueue := mq.RelayQueueName(accountID, agentType)

		// syncQueue is this session's own copy of the account's datasource
		// config syncs (proxy agents only). A forager may run as several
		// replicas of one agent, each with its own session, possibly on other
		// relay pods, and every replica must apply every sync — while the
		// request queues above hand each message to just one of them. So each
		// session binds a queue of its own to the sync exchange, and
		// POST /proxy/config/push publishes there (see mq.SyncExchangeName).
		// Its deliveries take the same path as requests below.
		var syncQueue string
		syncKey := mq.SyncRoutingKey(accountID, agentType)
		syncExchange := mq.SyncExchangeName(exchange)
		consumedQueues := sessionQueues
		if agentType == db.AgentTypeProxy {
			syncQueue = mq.SyncQueueName(accountID, agentType, uuid.NewString())
			consumedQueues = append(slices.Clone(sessionQueues), syncQueue)
		}

		// ensureQueue declares a session queue; per-agent queues expire once
		// no session has consumed them for a while (see mq.EnsureAgentQueue).
		ensureQueue := func(ctx context.Context, q string) error {
			switch q {
			case sharedQueue:
				return topo.EnsureQueue(ctx, q)
			case syncQueue:
				return topo.EnsureSyncQueue(ctx, q, syncKey)
			}
			return topo.EnsureAgentQueue(ctx, q)
		}
		logger.Info("[Register] starting session", "account", accountID, "agent_type", agentType, "agent_id", agentID, "queues", consumedQueues)

		// A session that has gone away is not a stuck session. Without this the
		// last failure of a disconnecting agent would keep the relay unhealthy
		// forever and restart the pod over a tenant that simply left.
		for _, q := range consumedQueues {
			defer healthTracker.SessionEnded(q)
			if q != sharedQueue && q != syncQueue {
				// Stop this replica routing to the per-agent queue the moment
				// its consumer goes away, rather than trusting a cached
				// "has consumers" answer for a few more seconds.
				defer topo.ForgetConsumerProbe(q)
			}
		}

		sessionStart := time.Now()
		// Orders as a string: a per-agent write from an older session loses.
		agentSession := sessionStart.UTC().Format("2006-01-02T15:04:05.000000000Z")
		if metrics.AsyncMetricsInstance != nil {
			metrics.AsyncMetricsInstance.IncWSSessions(metrics.AttrAccount(accountID))
			defer func() {
				metrics.AsyncMetricsInstance.DecWSSessions(metrics.AttrAccount(accountID))
				metrics.AsyncMetricsInstance.RecordWSSessionDuration(time.Since(sessionStart).Seconds(), metrics.AttrAccount(accountID))
			}()
		}

		// —— upgrade to WebSocket ——
		ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			c.JSON(http.StatusInternalServerError, utils.BuildError(500, "ws upgrade failed"))
			return
		}
		defer ws.Close() // nolint:errcheck

		const writeWait = 10 * time.Second
		// Until the greeting names the agent, assume an old one.
		pongWait := legacyReadTimeout
		extendReadDeadline := func() {
			ws.SetReadDeadline(time.Now().Add(pongWait)) // nolint:errcheck
		}
		extendReadDeadline()

		// wsMu serializes all writes (WriteMessage + WriteControl) to the
		// websocket connection.  gorilla/websocket requires that callers
		// ensure no concurrent calls to write methods.
		var wsMu sync.Mutex

		// 1) Handle client pings: reset deadline & reply with Pong
		ws.SetPingHandler(func(appData string) error {
			// reset our read deadline
			extendReadDeadline()
			// send back a Pong frame with the same payload
			wsMu.Lock()
			defer wsMu.Unlock()
			return ws.WriteControl(
				websocket.PongMessage,
				[]byte(appData),
				time.Now().Add(writeWait),
			)
		})

		// 2) The agent's pongs to our pings (see the pinger) refresh it too.
		ws.SetPongHandler(func(string) error {
			extendReadDeadline()
			return nil
		})
		ws.SetCloseHandler(func(code int, text string) error {
			logger.Info("ws close received", "code", code, "text", text)
			cancel()
			return nil
		})

		// —— initial greeting ——
		maxMessageBytes := cfg.WS.MaxMessageBytes
		greet, over, err := readAgentMessage(ws, maxMessageBytes, extendReadDeadline)
		if err != nil {
			logger.Error("greeting read failed", "err", err)
			return
		}
		if over != nil {
			logger.Error("greeting over the message size limit", "bytes", over.Size, "limit_bytes", maxMessageBytes)
			return
		}
		logger.Info("greeting", "payload", string(greet))

		// Extract agent build info from the greeting and persist it so the UI can
		// show which forager build a customer is running. Non-fatal — legacy
		// agents may not send these fields.
		var greeting struct {
			AgentVersion    string `json:"agent_version"`
			AgentCommit     string `json:"agent_commit"`
			AgentBuildTime  string `json:"agent_build_time"`
			ProtocolVersion string `json:"protocol_version"`
			Version         string `json:"version"` // legacy single-field form
			agentFacts
		}
		greetedVersion := ""
		if err := json.Unmarshal(greet, &greeting); err != nil {
			logger.Warn("greeting parse failed, skipping version persistence", "err", err)
		} else {
			version := greeting.AgentVersion
			if version == "" {
				version = greeting.Version
			}
			greetedVersion = version
			if err := store.UpdateAgentVersion(ctx, accountID, agentType, version, greeting.AgentCommit, greeting.AgentBuildTime, greeting.ProtocolVersion); err != nil {
				logger.Error("failed to persist agent version from greeting", "err", err, "account", accountID, "agent_type", agentType)
			} else if version != "" || greeting.AgentCommit != "" {
				logger.Info("persisted agent version from greeting",
					"account", accountID,
					"agent_type", agentType,
					"version", version,
					"commit", greeting.AgentCommit,
					"protocol_version", greeting.ProtocolVersion,
				)
			}
			persistAgentCapabilities(ctx, store, accountID, agentType, agentID, agentSession, greeting.agentFacts, logger)
		}

		// The reader goroutine below is the only one that reads pongWait after
		// this point; the handlers run inside its reads.
		pongWait = readTimeoutFor(agentType, greetedVersion, cfg.WS.ReadTimeout)
		extendReadDeadline()

		// —— update relay connection status when agent connects successfully ——
		connTransitioned, connTenant, connectedAt, cerr := store.UpdateRelayConnectionStatus(ctx, accountID, agentType, true, sessionStart)
		// The disconnect guard compares against the last_connected_at our own connect
		// write stored, not sessionStart, which that write always postdates. If the
		// connect write failed, sessionStart is the fallback: the row is older than it.
		sessionMark := sessionStart
		if cerr == nil && !connectedAt.IsZero() {
			sessionMark = connectedAt
		}
		if cerr != nil {
			logger.Error("failed to update relay connection status", "err", cerr, "account", accountID, "agent_type", agentType)
			// Continue processing even if status update fails
		} else {
			logger.Info("updated relay connection status to true", "account", accountID, "agent_type", agentType)
			if connTransitioned {
				go auditClient.Emit(logger, audit.Event{
					TenantId:      connTenant,
					AccountId:     accountID,
					EventTime:     time.Now().UTC(),
					EventCategory: audit.CategoryK8sRelay,
					EventType:     audit.TypeK8sRelayAgentConnected,
					EventState:    map[string]any{"account_id": accountID, "agent_type": agentType, "status": "CONNECTED"},
					EventActor:    audit.ActorK8sCollectorService,
					EventTarget:   accountID,
					EventAction:   audit.ActionUpdate,
					EventStatus:   audit.StatusSuccess,
					EventAttr:     map[string]any{"agent_type": agentType},
				})
			}
		}

		// —— ensure tenant topology ——
		for _, q := range consumedQueues {
			if err := ensureQueue(ctx, q); err != nil {
				logger.Error("ensure tenant failed", "err", err, "agent_type", agentType, "queue", q)
				return
			}
		}

		// —— shared state for dispatching replies ——
		wsWriteCh := make(chan []byte)
		replies := newReplyRouter()
		// Signed requests forwarded and not yet settled; see inFlightRequests.
		inFlight := newInFlightRequests()
		// Replies go out on their own channel; see sessionReplyChannel.
		replyCh := newSessionReplyChannel(connMgr.GetChannel)

		eg, egCtx := errgroup.WithContext(ctx)

		// safeSend avoids panics if wsWriteCh is closed
		safeSend := func(msg []byte) {
			defer func() {
				if r := recover(); r != nil {
					logger.Warn("wsWriteCh closed, skipping send", "recover", r)
				}
			}()
			select {
			case wsWriteCh <- msg:
			case <-egCtx.Done():
			}
		}

		// —— writer: pump wsWriteCh → WebSocket client ——
		eg.Go(func() error {
			for {
				select {
				case <-egCtx.Done():
					return egCtx.Err()
				case msg, ok := <-wsWriteCh:
					if !ok {
						return nil
					}
					wsMu.Lock()
					ws.SetWriteDeadline(time.Now().Add(writeWait)) // nolint:errcheck
					err := ws.WriteMessage(websocket.TextMessage, msg)
					wsMu.Unlock()
					if err != nil {
						if ce, ok := err.(*websocket.CloseError); ok {
							logger.Info("ws write closed", "code", ce.Code)
							return fmt.Errorf("%w: code %d", errWSClosed, ce.Code)
						}
						return fmt.Errorf("ws write error: %w", err)
					}
				}
			}
		})

		// —— heartbeat: record that this session is still alive ——
		//
		// The row otherwise only records when a session *started*, which is
		// not evidence that it is still up. api-server's "Agent Status Check"
		// cron retires agents that have not been heard from in 30 minutes, and
		// with nothing refreshing that timestamp it was retiring healthy
		// long-lived sessions (nudgebee/nudgebee#36114). This is what it reads
		// instead. Also re-asserts CONNECTED, so a lost connect write repairs
		// itself within one interval instead of stranding the account.
		eg.Go(func() error {
			ticker := time.NewTicker(relaySessionHeartbeatInterval)
			defer ticker.Stop()
			for {
				select {
				case <-egCtx.Done():
					return egCtx.Err()
				case <-ticker.C:
					// Per-agent liveness rides the same tick: a forager with no
					// datasources sends no health reports, and would otherwise
					// look gone 25 minutes after it connected.
					touchAgentLiveness(egCtx, store, accountID, agentType, agentID, agentSession, logger)
					if err := store.TouchRelaySession(egCtx, accountID, agentType); err != nil && egCtx.Err() == nil {
						// Not fatal to the session: the socket is fine and the
						// next tick retries. Only the cron's view goes stale.
						// A cancelled context means the session is ending and
						// the write was abandoned on purpose — not a warning.
						logger.Warn("failed to record relay session heartbeat", "err", err, "account", accountID, "agent_type", agentType)
					}
				}
			}
		})

		// —— pinger: send periodic pings to keep the connection alive through LBs ——
		eg.Go(func() error {
			ticker := time.NewTicker(cfg.WS.PingInterval)
			defer ticker.Stop()
			for {
				select {
				case <-egCtx.Done():
					return egCtx.Err()
				case <-ticker.C:
					wsMu.Lock()
					ws.SetWriteDeadline(time.Now().Add(writeWait)) // nolint:errcheck
					err := ws.WriteMessage(websocket.PingMessage, nil)
					wsMu.Unlock()
					if err != nil {
						return fmt.Errorf("ws ping error: %w", err)
					}
				}
			}
		})

		// —— closer: close the socket as soon as the session ends ——
		//
		// The reader blocks in NextReader and never looks at egCtx, and while
		// the agent keeps pinging its read deadline keeps moving. Without this,
		// a session ended by any other goroutine (the probe below, a failed
		// write) left the socket open: eg.Wait stayed blocked on the reader, the
		// row stayed CONNECTED, and the agent, still answered by our pongs,
		// never redialled. Not under wsMu: Close is safe alongside other calls,
		// and a blocked write can hold wsMu for writeWait.
		eg.Go(func() error {
			<-egCtx.Done()
			ws.Close() // nolint:errcheck
			return nil
		})

		// —— probe: end the session if the agent stops answering ——
		probe := &sessionProbe{
			interval:   cfg.Health.SessionProbeInterval,
			firstDelay: sessionProbeFirstDelay,
			timeout:    sessionProbeTimeout,
			maxMisses:  sessionProbeMaxMisses,
			replies:    replies,
			send:       safeSend,
			// Signed as a real request to this agent type is, so a proxy
			// agent that verifies signatures answers it without logging a
			// verification failure.
			sign: func(payload []byte) []byte {
				switch {
				case agentType == db.AgentTypeProxy:
					return signPayload(payload, signer, logger)
				case agentType == "k8s" && cfg.Signing.SignK8sEnabled:
					return signK8sPayload(payload, signer, logger)
				}
				return payload
			},
			record: func(result string) {
				if metrics.SessionProbes != nil {
					metrics.SessionProbes.Add(ctx, 1, metric.WithAttributes(
						metrics.AttrAccount(accountID), attribute.String("result", result)))
				}
			},
		}
		eg.Go(func() error {
			err := probe.run(egCtx)
			if errors.Is(err, errSessionUnresponsive) {
				logger.Error("agent stopped answering probes; ending session so it reconnects",
					"account", accountID, "agent_type", agentType, "agent_id", agentID,
					"misses", sessionProbeMaxMisses, "session_age", time.Since(sessionStart).Truncate(time.Second).String())
				if metrics.SessionsClosedUnresponsive != nil {
					metrics.SessionsClosedUnresponsive.Add(ctx, 1, metric.WithAttributes(metrics.AttrAccount(accountID)))
				}
			}
			return err
		})

		// —— reader: demultiplex replies from client, handle unsolicited agent messages ——
		eg.Go(func() error {
			var dispatch datasourceDispatch
			// Health updates are saved by one goroutine per connection; a tick that
			// arrives while one is being saved replaces any tick still waiting, so
			// the newest state is saved next and a burst costs no extra goroutines.
			var healthBusy atomic.Bool
			var healthNext atomic.Pointer[[]byte]
			for {
				extendReadDeadline()
				raw, over, err := readAgentMessage(ws, maxMessageBytes, extendReadDeadline)
				if err != nil {
					if ce, ok := err.(*websocket.CloseError); ok {
						logger.Info("ws read closed", "code", ce.Code)
						return fmt.Errorf("%w: code %d", errWSClosed, ce.Code)
					}
					return fmt.Errorf("ws read error: %w", err)
				}
				if over != nil {
					// Fail only the request this reply was for, at once,
					// instead of leaving it to time out.
					logger.Warn("agent message over the size limit, discarded",
						"request_id", over.RequestID, "bytes", over.Size, "limit_bytes", maxMessageBytes)
					metrics.WS_MessageErrors.Add(ctx, 1, metric.WithAttributes(
						metrics.AttrAccount(accountID), attribute.String("reason", "over_ws_limit")))
					if over.RequestID == "" {
						continue
					}
					raw = oversizedReply(over, maxMessageBytes)
				}
				var msg struct {
					RequestID string `json:"request_id"`
					Action    string `json:"action"`
				}
				if err := json.Unmarshal(raw, &msg); err != nil {
					metrics.WS_MessageErrors.Add(ctx, 1, metric.WithAttributes(
						metrics.AttrAccount(accountID), attribute.String("reason", "malformed")))
					continue
				}

				// Handle unsolicited agent messages (no request_id, has action).
				// Only proxy agents report datasources; from any other agent the
				// message is ignored.
				if isDatasourceAction(msg.Action) && agentType != db.AgentTypeProxy {
					logger.Warn("ignoring datasource message from a non-proxy agent", "account_id", accountID, "agent_type", agentType, "action", msg.Action)
					continue
				}
				if msg.Action == "datasource_health_update" {
					healthNext.Store(&raw)
					if healthBusy.CompareAndSwap(false, true) {
						go func() {
							for {
								for next := healthNext.Swap(nil); next != nil; next = healthNext.Swap(nil) {
									handleDatasourceHealthUpdate(egCtx, store, accountID, agentType, agentID, agentSession, *next, logger)
								}
								healthBusy.Store(false)
								// A tick stored after the last Swap but before the Store
								// above found the flag still set; take it here.
								if healthNext.Load() == nil || !healthBusy.CompareAndSwap(false, true) {
									return
								}
							}
						}()
					}
					continue
				}
				if msg.Action == "datasource_inventory" {
					dispatch.inventory(egCtx, func() {
						handleDatasourceInventory(egCtx, store, cacheInvalidator, accountID, agentType, agentID, raw, logger)
					})
					continue
				}
				if msg.Action == "datasource_metadata" {
					dispatch.metadata(egCtx, func() {
						if handleDatasourceMetadata(egCtx, store, cacheInvalidator, accountID, agentType, raw, logger) && connTenant != "" {
							go auditClient.Emit(logger, audit.Event{
								TenantId:      connTenant,
								AccountId:     accountID,
								EventTime:     time.Now().UTC(),
								EventCategory: audit.CategoryK8sRelay,
								EventType:     audit.TypeK8sRelayProxyDatasourcesReported,
								EventState:    map[string]any{"account_id": accountID, "agent_type": agentType},
								EventActor:    audit.ActorK8sCollectorService,
								EventTarget:   accountID,
								EventAction:   audit.ActionUpdate,
								EventStatus:   audit.StatusSuccess,
								EventAttr:     map[string]any{"agent_type": agentType},
							})
						}
					})
					continue
				}

				switch found, delivered := replies.route(msg.RequestID, raw); {
				case !found:
					logger.Warn("no handler for reply", "request_id", msg.RequestID)
				case !delivered:
					logger.Warn("dropping duplicate reply", "request_id", msg.RequestID)
				}
			}
		})

		// —— answer requests that died in the queue ——
		// Runs for as long as the session does, so a caller whose request aged
		// out behind a full prefetch window fails fast instead of hanging until
		// its own timeout. See consumeExpiredRequests.
		for _, q := range sessionQueues {
			eg.Go(func() error {
				return consumeExpiredRequests(egCtx, connMgr, q, accountID, logger)
			})
		}

		// pushFullConfigSync sends this session's agent every proxy datasource
		// of the account and waits (bounded) for its ack. It runs when the
		// session starts and again whenever the session's sync queue is
		// consumed anew after a broker channel drop: the queue is auto-delete,
		// so syncs published while it was gone reached the other replicas but
		// not this one.
		pushFullConfigSync := func(reason string) {
			datasources, err := store.QueryProxyDatasources(egCtx, accountID)
			if err != nil {
				if egCtx.Err() == nil { // not just the session ending
					logger.Error("failed to query proxy datasources for config sync", "account_id", accountID, "reason", reason, "err", err)
				}
				return
			}
			if len(datasources) == 0 && reason == "initial" {
				logger.Info("no proxy datasources to sync on connect", "account_id", accountID)
				return
			}

			reqID := uuid.NewString()
			pushMsg := map[string]any{
				"action":      "datasource_config_sync",
				"request_id":  reqID,
				"account_id":  accountID,
				"datasources": datasources,
			}
			payload, err := json.Marshal(pushMsg)
			if err != nil {
				logger.Error("failed to marshal config sync", "reason", reason, "err", err)
				return
			}

			// Register to wait for ack
			ch, release := replies.register(reqID)
			defer release()

			payload = signPayload(payload, signer, logger)
			safeSend(payload)
			logger.Info("sent full config sync to proxy agent",
				"account_id", accountID,
				"reason", reason,
				"datasource_count", len(datasources),
				"request_id", reqID,
			)

			select {
			case <-ch:
				logger.Info("proxy agent acknowledged full config sync", "account_id", accountID, "reason", reason, "request_id", reqID)
			case <-time.After(30 * time.Second):
				logger.Warn("proxy agent did not ack full config sync within timeout", "account_id", accountID, "reason", reason, "request_id", reqID)
			case <-egCtx.Done():
			}
		}

		// —— consumer + dispatch with auto‐reconnect, one per session queue ——
		for qi, queue := range consumedQueues {
			consumerTag := fmt.Sprintf("reg-%s-%d-%d", accountID, time.Now().UnixNano(), qi)
			eg.Go(func() error {
				var reattached func()
				if queue == syncQueue {
					reattached = func() {
						eg.Go(func() error {
							pushFullConfigSync("sync queue re-attached")
							return nil
						})
					}
				}
				return consumeSessionQueue(egCtx, connMgr, topo, healthTracker, ensureQueue, queue, consumerTag, cfg.RabbitMQ.PrefetchCount, logger, reattached,
					func(_ *amqp.Channel, d amqp.Delivery) {
						// dispatch each delivery in its own goroutine
						eg.Go(func() error {
							start := time.Now()
							defer func() {
								metrics.WS_InFlightRequests.Add(ctx, -1, metric.WithAttributes(metrics.AttrAccount(accountID)))
								metrics.WS_RequestDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(metrics.AttrAccount(accountID)))
							}()
							if metrics.AsyncMetricsInstance != nil {
								metrics.AsyncMetricsInstance.IncWSInFlightRequests(metrics.AttrAccount(accountID))
								metrics.AsyncMetricsInstance.IncWSMessages(metrics.AttrAccount(accountID))
							}

							// Extract action details using zero-copy gjson
							actionName := gjson.GetBytes(d.Body, "body.action_name").String()
							requestID := gjson.GetBytes(d.Body, "request_id").String()

							// Continue the request trace injected on publish (pkg/mq
							// rpc_client) so this delivery's logs correlate with the
							// originating backend request. The session logger carries the
							// WS registration's trace_id, so rebuild from rootLogger when
							// a per-request trace is present — With can't replace an
							// already-stamped key. Deliveries without trace headers keep
							// the session logger (current behavior).
							baseLogger := logger
							if sc := trace.SpanContextFromContext(mq.ExtractTraceContext(context.Background(), d.Headers)); sc.IsValid() {
								baseLogger = rootLogger.With("account_id", accountID,
									"trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String())
							}
							deliveryLogger := baseLogger.With(
								"corr_id", d.CorrelationId,
								"request_id", requestID,
								"action", actionName,
								"account", accountID,
							)

							// A config sync fanned out to every session of the
							// account (see syncQueue). The caller settles on all
							// their answers (mq.RPCClient.CallFanout); one that
							// comes after that finds it already settled.
							fanout := d.Exchange == syncExchange

							deliveryLogger.Info("processing action")
							// A redelivery of a request this session is still
							// waiting on: the channel dropped before its ack. The
							// first copy answers the caller; forwarding this one
							// would only earn a replayed-nonce rejection that can
							// reach the caller first. See inFlightRequests.
							skip, endInFlight := inFlight.claim(d)
							defer endInFlight()
							if skip {
								deliveryLogger.Warn("redelivered request is still in flight here, not forwarding it again")
								d.Ack(false) // nolint
								metrics.WS_RepliesDelivered.Add(ctx, 1, metric.WithAttributes(
									metrics.AttrAccount(accountID), attribute.String("delivery", "redelivered_in_flight")))
								return nil
							}

							// Spend what is left of the publisher's budget
							// instead of starting a fresh full-length timer.
							// See mq.HeaderRelayDeadline.
							budget := cfg.HTTP.ReadTimeout
							if deadline, ok := mq.DeadlineFromHeaders(d.Headers); ok {
								// Still capped by our own timeout, so a publisher
								// with skewed config can never buy a longer slot
								// than this process would have granted anyway.
								if remaining := time.Until(deadline); remaining < budget {
									budget = remaining
								}
							}
							if budget <= 0 {
								// Already past the caller's deadline while this
								// message queued. Forwarding it would only make
								// the agent produce a reply nobody can receive.
								deliveryLogger.Warn("request expired before delivery")
								d.Ack(false) // nolint
								metrics.WS_RepliesDelivered.Add(ctx, 1, metric.WithAttributes(
									metrics.AttrAccount(accountID), attribute.String("delivery", "expired")))
								return nil
							}

							// Register the reply channel *before* handing the
							// request to the agent: the WebSocket reader logs
							// and drops any reply whose request ID has no entry
							// here, so an agent fast enough to answer before
							// this goroutine is rescheduled had its reply lost.
							ch, release := replies.register(d.CorrelationId)
							defer release()

							// forward to WebSocket, telling the agent how long
							// we will wait so it stops work nobody is waiting for
							safeSend(withRelayTimeout(d.Body, budget))
							deliveryLogger.Debug("awaiting reply")

							// When the caller is in this process, it closes this
							// channel the moment it gives up — typically its HTTP
							// client disconnecting, long before the budget above
							// expires. Watching it releases the prefetch slot at
							// the caller's real abort instead of holding it for
							// the remainder of a wait nobody is left for.
							//
							// Not for a fanned-out sync: once the caller has
							// settled (another session reported a failure, say),
							// this agent still has to apply the sync, and its
							// answer is the only sign it has.
							var abandoned <-chan struct{}
							if instance, _ := d.Headers[mq.HeaderRelayInstance].(string); !fanout && rpcClient != nil && instance == rpcClient.InstanceID() {
								abandoned = rpcClient.AbandonCh(d.CorrelationId)
							}

							timeout := time.NewTimer(budget)
							defer timeout.Stop()

							select {
							case reply := <-ch:
								deliveryLogger.Info("received reply from agent")

								// The relay publishes the request and, here, receives its
								// reply. When the caller blocked in rpcClient.Call sits in
								// this same process — every request at the chart's default
								// replicaCount: 1 — hand the reply over directly.
								// Publishing would serialise a multi-megabyte payload out
								// to RabbitMQ purely for our own consumer to reassemble.
								//
								// A request we published ourselves is owed to nobody else,
								// so when its caller has already timed out the reply is
								// dropped rather than republished onto our own reply queue
								// for our own consumer to discard.
								if delivered, isLocal := deliverReplyLocally(rpcClient, d, reply); isLocal {
									route := "local"
									switch {
									case delivered:
										deliveryLogger.Info("reply delivered in-process")
									case fanout:
										route = "dropped"
										// The caller already settled; a failure from this
										// replica is still worth seeing (it did not apply the sync).
										if mq.FanoutReplyFailed(reply) {
											deliveryLogger.Warn("a local replica answered after another and reported a failure", "body", string(reply))
										} else {
											deliveryLogger.Debug("config sync already answered by another session, dropping reply")
										}
									default:
										route = "dropped"
										deliveryLogger.Warn("local caller gone, dropping reply")
									}
									d.Ack(false) // nolint
									metrics.WS_RepliesDelivered.Add(ctx, 1, metric.WithAttributes(
										metrics.AttrAccount(accountID), attribute.String("delivery", route)))
									return nil
								}

								replySize := len(reply)
								reply, fitted := fitReplyToBroker(reply, requestID, cfg.RabbitMQ.MaxMessageBytes)
								if fitted {
									deliveryLogger.Warn("agent reply over the broker's message limit, replying 413 instead",
										"bytes", replySize, "limit", cfg.RabbitMQ.MaxMessageBytes)
									metrics.WS_MessageErrors.Add(ctx, 1, metric.WithAttributes(
										metrics.AttrAccount(accountID), attribute.String("reason", "over_broker_limit")))
								}
								var replyHeaders amqp.Table
								if fanout {
									replyHeaders = amqp.Table{mq.HeaderRelayFanout: true}
								}
								err := replyCh.publish(d.ReplyTo, amqp.Publishing{
									ContentType:   "application/json",
									Body:          reply,
									CorrelationId: d.CorrelationId,
									Timestamp:     time.Now(),
									Headers:       replyHeaders,
								})
								if err != nil {
									deliveryLogger.Error("publish failed in register", "err", err)
									d.Nack(false, false) // nolint
									metrics.WS_MessageErrors.Add(ctx, 1, metric.WithAttributes(
										metrics.AttrAccount(accountID), attribute.String("reason", "publish_failed")))
								} else {
									deliveryLogger.Info("reply published successfully")
									d.Ack(false) // nolint
									metrics.WS_RepliesDelivered.Add(ctx, 1, metric.WithAttributes(
										metrics.AttrAccount(accountID), attribute.String("delivery", "amqp")))
								}
								logger.Debug("reply sent", "corr_id", d.CorrelationId, "account", accountID)
							case <-abandoned:
								// Ack rather than Nack: the request was handled
								// to the extent anyone still cares about, so
								// dead-lettering it would only add noise.
								d.Ack(false) // nolint
								deliveryLogger.Info("caller gave up, releasing prefetch slot")
								metrics.WS_RepliesDelivered.Add(ctx, 1, metric.WithAttributes(
									metrics.AttrAccount(accountID), attribute.String("delivery", "abandoned")))

							case <-timeout.C:
								d.Nack(false, false) // nolint
								deliveryLogger.Warn("request timeout")
								// Counted here as a delivery outcome, not as
								// nb_relay_ws_request_timeouts_total: that
								// counter is incremented by the caller-side
								// handler for the same request, and counting it
								// on both sides double-counted every timeout.
								metrics.WS_RepliesDelivered.Add(ctx, 1, metric.WithAttributes(
									metrics.AttrAccount(accountID), attribute.String("delivery", "timeout")))
							case <-egCtx.Done():
								deliveryLogger.Info("context canceled, sending error reply")
								// Send an error reply matching AgentResponse format so the
								// RPC caller fails fast instead of waiting for the full timeout.
								errReply := []byte(`{"status_code":502,"action":"error","data":"agent connection lost"}`)
								if err := replyCh.publish(d.ReplyTo, amqp.Publishing{
									ContentType:   "application/json",
									Body:          errReply,
									CorrelationId: d.CorrelationId,
									Timestamp:     time.Now(),
								}); err != nil {
									deliveryLogger.Warn("failed to publish error reply", "err", err)
									d.Nack(false, false) // nolint
								} else {
									d.Ack(false) // nolint
								}
							}

							return nil
						})
					})
			})
		}

		// —— initial config sync for proxy agents ——
		if agentType == db.AgentTypeProxy {
			eg.Go(func() error {
				// Brief delay to let the consumer goroutine start consuming
				select {
				case <-time.After(2 * time.Second):
				case <-egCtx.Done():
					return egCtx.Err()
				}
				pushFullConfigSync("initial")
				return nil
			})
		}

		// —— wait for everything to finish ——
		// errors.Is, not !=: several goroutines in this group wrap their cause
		// (the consumer's "get channel: %w" among them), so a plain comparison
		// reported every clean shutdown as a session failure.
		waitErr := eg.Wait()
		// Every delivery goroutine is in eg, so nothing publishes any more.
		replyCh.close()
		if err := waitErr; !sessionEndedCleanly(err) {
			logger.Error("register session ended with error", "err", err, "account", accountID)
		} else {
			logger.Info("register session ended cleanly", "account", accountID)
		}

		// This proxy agent's own record: its session ended, whatever the
		// account-level status below says about the account's other agents.
		markAgentDisconnected(context.Background(), store, accountID, agentType, agentID, agentSession, logger)

		// —— mark agent as disconnected (only if no newer session has connected) ——
		discTransitioned, discTenant, _, derr := store.UpdateRelayConnectionStatus(context.Background(), accountID, agentType, false, sessionMark)
		if derr != nil {
			logger.Error("failed to update relay disconnect status", "err", derr, "account", accountID, "agent_type", agentType)
		} else {
			logger.Info("updated relay connection status to false", "account", accountID, "agent_type", agentType)
			if discTransitioned {
				go auditClient.Emit(logger, audit.Event{
					TenantId:      discTenant,
					AccountId:     accountID,
					EventTime:     time.Now().UTC(),
					EventCategory: audit.CategoryK8sRelay,
					EventType:     audit.TypeK8sRelayAgentDisconnected,
					EventState:    map[string]any{"account_id": accountID, "agent_type": agentType, "status": "NOT_CONNECTED"},
					EventActor:    audit.ActorK8sCollectorService,
					EventTarget:   accountID,
					EventAction:   audit.ActionUpdate,
					EventStatus:   audit.StatusSuccess,
					EventAttr:     map[string]any{"agent_type": agentType},
				})
			}
		}
	}
}

// isDatasourceAction reports whether action is one of the unsolicited messages
// in which a proxy agent reports its datasources.
func isDatasourceAction(action string) bool {
	switch action {
	case "datasource_health_update", "datasource_inventory", "datasource_metadata":
		return true
	}
	return false
}

// datasourceDispatch orders each kind of message and makes metadata wait for
// earlier inventory, without blocking socket reads or inventory behind retries.
type datasourceDispatch struct {
	inventoryDone <-chan struct{}
	metadataDone  <-chan struct{}
}

func (d *datasourceDispatch) inventory(ctx context.Context, handle func()) <-chan struct{} {
	d.inventoryDone = runAfterDatasourceMessages(ctx, handle, d.inventoryDone)
	return d.inventoryDone
}

func (d *datasourceDispatch) metadata(ctx context.Context, handle func()) <-chan struct{} {
	d.metadataDone = runAfterDatasourceMessages(ctx, handle, d.inventoryDone, d.metadataDone)
	return d.metadataDone
}

func runAfterDatasourceMessages(ctx context.Context, handle func(), previous ...<-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, pending := range previous {
			if pending == nil {
				continue
			}
			select {
			case <-pending:
			case <-ctx.Done():
				return
			}
		}
		if ctx.Err() == nil {
			handle()
		}
	}()
	return done
}

// handleDatasourceHealthUpdate processes health status messages from proxy agents
// and persists them to the agent's connection_status JSONB in the database.
//
// Note: the forager sends agent_version/agent_commit with every health tick, but
// we deliberately don't persist them here. The forager's version is linker-injected
// and immutable within a process — any real upgrade path (installer, Helm rolling
// update, pod restart, network flap) opens a new websocket session, which re-fires
// the greeting and re-captures the version. Writing the same value every tick would
// just add churn to a hot row.
func handleDatasourceHealthUpdate(ctx context.Context, store db.AgentStore, accountID, agentType, agentID, session string, raw []byte, logger *slog.Logger) {
	var msg struct {
		Action      string         `json:"action"`
		Datasources map[string]any `json:"datasources"`
		agentFacts
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		logger.Error("failed to parse datasource health update", "err", err)
		return
	}

	// The facts ride on every tick so the relay's record cannot go stale;
	// the store short-circuits when nothing changed.
	persistAgentCapabilities(ctx, store, accountID, agentType, agentID, session, msg.agentFacts, logger)

	if len(msg.Datasources) == 0 {
		return
	}

	if err := store.UpdateDatasourceHealth(ctx, accountID, agentType, msg.Datasources); err != nil {
		logger.Error("failed to persist datasource health", "account_id", accountID, "err", err)
		return
	}

	logger.Info("datasource health updated", "account_id", accountID, "datasource_count", len(msg.Datasources))
}

// agentFacts are the fields a forager reports about itself in its greeting
// and repeats on every health tick: whether it rejects unsigned messages,
// the key credentials must be sealed to, and its capability map. Legacy
// agents send only the capability map, or nothing.
type agentFacts struct {
	SigningEnforced       *bool           `json:"signing_enforced"`
	SecretRefAllowlistSet *bool           `json:"secret_ref_allowlist_set"`
	EncPublicKey          string          `json:"enc_public_key"`
	EncKeyID              string          `json:"enc_key_id"`
	Capabilities          map[string]bool `json:"capabilities"`
}

// capabilities converts the reported facts to the stored record. A legacy
// agent that reports none still gets a record (liveness only), so api-server
// can tell "connected but too old" from "not connected".
func (f agentFacts) capabilities() db.AgentCapabilities {
	return db.AgentCapabilities{
		SigningEnforced:       f.SigningEnforced,
		SecretRefAllowlistSet: f.SecretRefAllowlistSet,
		EncPublicKey:          f.EncPublicKey,
		EncKeyID:              f.EncKeyID,
		Features:              f.Capabilities,
	}
}

// persistAgentCapabilities records that the proxy agent agentID is connected
// now, with what it reported about itself, on its own agent row. Only proxy
// agents carry a per-agent record; the k8s agent's status stays per account.
func persistAgentCapabilities(ctx context.Context, store db.AgentStore, accountID, agentType, agentID, session string, facts agentFacts, logger *slog.Logger) {
	if agentID == "" || agentType != db.AgentTypeProxy {
		return
	}
	caps := facts.capabilities()
	stampLiveness(&caps, session)
	if err := store.UpdateAgentCapabilities(ctx, accountID, agentType, agentID, caps); err != nil {
		logger.Error("failed to persist agent capabilities", "err", err, "account", accountID, "agent_id", agentID)
		return
	}
	if err := store.TouchAgentSession(ctx, accountID, agentType, agentID, session); err != nil {
		logger.Error("failed to record agent session liveness", "err", err, "account", accountID, "agent_id", agentID)
	}
	logger.Debug("agent capabilities recorded", "account", accountID, "agent_id", agentID, "enc_key_id", caps.EncKeyID)
}

// touchAgentLiveness refreshes only connected/last_seen, leaving the facts
// the agent reported as they are.
func touchAgentLiveness(ctx context.Context, store db.AgentStore, accountID, agentType, agentID, session string, logger *slog.Logger) {
	if agentID == "" || agentType != db.AgentTypeProxy {
		return
	}
	var caps db.AgentCapabilities
	stampLiveness(&caps, session)
	if err := store.UpdateAgentCapabilities(ctx, accountID, agentType, agentID, caps); err != nil && ctx.Err() == nil {
		logger.Warn("failed to refresh agent liveness", "err", err, "account", accountID, "agent_id", agentID)
	}
	// The record above is dropped when a newer replica session wrote last;
	// this per-session entry is not, so every replica keeps the agent live.
	if err := store.TouchAgentSession(ctx, accountID, agentType, agentID, session); err != nil && ctx.Err() == nil {
		logger.Warn("failed to refresh agent session liveness", "err", err, "account", accountID, "agent_id", agentID)
	}
}

func stampLiveness(caps *db.AgentCapabilities, session string) {
	connected := true
	caps.Connected = &connected
	caps.LastSeen = time.Now().UTC().Format(time.RFC3339)
	caps.Session = session
}

// markAgentDisconnected records that proxy agent agentID's session ended —
// only if no newer session of the same agent has written since.
func markAgentDisconnected(ctx context.Context, store db.AgentStore, accountID, agentType, agentID, session string, logger *slog.Logger) {
	if agentID == "" || agentType != db.AgentTypeProxy {
		return
	}
	if err := store.MarkAgentDisconnected(ctx, accountID, agentType, agentID, session); err != nil {
		logger.Error("failed to record agent disconnect", "err", err, "account", accountID, "agent_id", agentID)
	}
}

// handleDatasourceInventory processes inventory messages from proxy agents
// and auto-registers locally configured datasources as integrations, owned by
// agentID (see db.UpsertAgentDatasources).
//
// It then tells llm-server to drop the account's integration caches, so a
// newly registered (or removed) datasource is usable by Nubi immediately
// instead of after the cache TTL. That happens even when the upsert partly
// failed: whatever did land (including stale removal) is a change.
func handleDatasourceInventory(ctx context.Context, store db.AgentStore, invalidator mq.LLMCacheInvalidator, accountID, agentType, agentID string, raw []byte, logger *slog.Logger) {
	var msg struct {
		Action      string               `json:"action"`
		Datasources []db.AgentDatasource `json:"datasources"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		logger.Error("failed to parse datasource inventory", "err", err)
		return
	}

	if len(msg.Datasources) == 0 {
		return
	}

	err := store.UpsertAgentDatasources(ctx, accountID, agentType, agentID, msg.Datasources)
	if invalidator != nil {
		invalidator.InvalidateAccounts(accountID)
	}
	if err != nil {
		logger.Error("failed to upsert agent datasources", "account_id", accountID, "agent_id", agentID, "err", err)
		return
	}

	logger.Info("agent datasources registered", "account_id", accountID, "agent_id", agentID, "datasource_count", len(msg.Datasources))
}

// metadataRetryDelays are the backoffs between retries of a metadata update
// that arrives before its datasource_inventory counterpart. Sums to ~7.5s.
var metadataRetryDelays = []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second, 4 * time.Second}

// handleDatasourceMetadata processes metadata messages from proxy agents
// and persists version/connection info to the integrations table.
//
// If metadata arrives before inventory's INSERT has
// created the integrations row, the UPDATE here matches zero rows and the
// labels are lost — the row that inventory then INSERTs keeps its default
// '{}' labels until the agent happens to send metadata again on a future
// reconnect (see #38718). This retries only the keys that raced, narrowing
// that window. Messages received after inventory wait for it to complete.
//
// When any integration's labels actually changed, llm-server's caches for the
// account are invalidated: labels carry what Nubi reads to resolve a target
// (e.g. an ssh datasource's allowed_hosts).
//
// It reports whether a discovery datasource's metadata was persisted. The agent
// sends metadata once per session, so this is the point a new, reconnected or
// restarted agent's discovery scope is known to the server, and the caller asks
// the server to sweep it.
func handleDatasourceMetadata(ctx context.Context, store db.AgentStore, invalidator mq.LLMCacheInvalidator, accountID, agentType string, raw []byte, logger *slog.Logger) (discoveryReported bool) {
	var msg struct {
		Action   string                    `json:"action"`
		Metadata map[string]map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		logger.Error("failed to parse datasource metadata", "err", err)
		return
	}

	if len(msg.Metadata) == 0 {
		return
	}

	pending := msg.Metadata
	var notFound []string
	labelsChanged := false
	// Invalidate on every exit path once something changed, including an
	// error or cancellation after an earlier attempt already wrote labels.
	defer func() {
		if labelsChanged && invalidator != nil {
			invalidator.InvalidateAccounts(accountID)
		}
	}()
	for attempt := 0; ; attempt++ {
		nf, changed, err := store.UpdateDatasourceMetadata(ctx, accountID, agentType, pending)
		notFound = nf
		labelsChanged = labelsChanged || changed
		if err != nil {
			logger.Error("failed to persist datasource metadata", "account_id", accountID, "err", err)
			return
		}
		if len(notFound) == 0 || attempt >= len(metadataRetryDelays) {
			break
		}
		logger.Warn("datasource metadata raced its integration row, retrying",
			"account_id", accountID, "datasources", notFound, "attempt", attempt+1)
		select {
		case <-time.After(metadataRetryDelays[attempt]):
		case <-ctx.Done():
			return
		}
		pending = make(map[string]map[string]any, len(notFound))
		for _, dsID := range notFound {
			pending[dsID] = msg.Metadata[dsID]
		}
	}

	if len(notFound) > 0 {
		logger.Warn("datasource metadata still unmatched after retries, giving up",
			"account_id", accountID, "datasources", notFound)
	}

	logger.Info("datasource metadata updated", "account_id", accountID, "datasource_count", len(msg.Metadata)-len(notFound))

	for dsID, meta := range msg.Metadata {
		if !slices.Contains(notFound, dsID) && advertisesDiscoverySweep(meta) {
			return true
		}
	}
	return false
}

// advertisesDiscoverySweep reports whether a datasource's metadata lists the
// discovery_sweep action, i.e. it is a discovery datasource that can sweep.
func advertisesDiscoverySweep(meta map[string]any) bool {
	actions, _ := meta["actions"].([]any)
	for _, a := range actions {
		if s, ok := a.(string); ok && s == "discovery_sweep" {
			return true
		}
	}
	return false
}

// withRelayTimeout adds relay_timeout_ms — how much longer the relay will wait
// for this request's reply — to the message sent to the agent. A duration, not
// a timestamp, because the agent runs on the customer's clock. It is added
// after signing and is safe to: the k8s signature covers only the `body`
// bytes, which sjson leaves untouched, and the proxy signature covers named
// fields. Agents that predate the field ignore it. On failure the message goes
// out unchanged, which only means the agent falls back to its own timeout.
func withRelayTimeout(msg []byte, budget time.Duration) []byte {
	ms := max(budget.Milliseconds(), 1)
	out, err := sjson.SetBytes(msg, "relay_timeout_ms", ms)
	if err != nil {
		return msg
	}
	return out
}
