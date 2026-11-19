package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"nudgebee/runbook/api"
	"nudgebee/runbook/common"
	"nudgebee/runbook/config"
	"nudgebee/runbook/internal/events"
	"nudgebee/runbook/internal/storage"
	"nudgebee/runbook/internal/system"
	"nudgebee/runbook/internal/tasks"
	"nudgebee/runbook/internal/tasks/safehttp"
	"nudgebee/runbook/internal/templatesource"
	"nudgebee/runbook/internal/tracing"
	"nudgebee/runbook/internal/workflow"
	configSvc "nudgebee/runbook/services/config"
	"nudgebee/runbook/services/optimizer"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/interceptor"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	temporalworkflow "go.temporal.io/sdk/workflow"
	"google.golang.org/grpc"
)

// buildEncryptionCodec assembles the Temporal payload encryption codec from
// config. The legacy single key (nudgebee_encryption_key) is registered under
// the empty-string id and is the default primary; nudgebee_encryption_key_previous
// joins it in that slot, decrypt-only, so payloads without a key-id written under
// either key stay readable across a rotation. nudgebee_encryption_keys adds
// versioned keys, and nudgebee_encryption_primary_key_id promotes one of them to
// seal new writes while older keys keep decrypting history.
// Returns nil (with a warning) when no key is configured. Exits on misconfig.
func buildEncryptionCodec() *workflow.EncryptionCodec {
	keys := map[string][]byte{}
	primaryID := ""
	var legacyPrevious []byte

	decodeKey := func(id, hexKey string) []byte {
		decoded, err := hex.DecodeString(hexKey)
		if err != nil {
			slog.Error("invalid Temporal encryption key (not hex)", "keyID", id, "error", err)
			os.Exit(1)
		}
		return decoded
	}

	if key := config.Config.NudgebeeEncryptionKey; key != "" {
		keys[""] = decodeKey("", key) // legacy/default primary
	}
	if key := config.Config.NudgebeeEncryptionKeyPrevious; key != "" {
		legacyPrevious = decodeKey("previous", key)
	}
	fingerprints := []any{}
	for id, hexKey := range config.Config.NudgebeeEncryptionKeys {
		if id == "" {
			slog.Error("nudgebee_encryption_keys must not use the empty-string id (reserved for the legacy key)")
			os.Exit(1)
		}
		keys[id] = decodeKey(id, hexKey)
		fingerprints = append(fingerprints, "key_fp_"+id, common.KeyFingerprint(hexKey))
	}
	if id := config.Config.NudgebeeEncryptionPrimaryKeyID; id != "" {
		primaryID = id
	}

	if len(keys) == 0 {
		slog.Warn("no Temporal encryption key configured; payloads (including resolved secrets) will be stored unencrypted")
		return nil
	}

	codec, err := workflow.NewEncryptionCodec(keys, primaryID, legacyPrevious)
	if err != nil {
		slog.Error("unable to create Temporal payload encryption codec", "error", err)
		os.Exit(1)
	}
	slog.Info("Temporal payload encryption keyring loaded", append([]any{"primary_key_id", primaryID}, fingerprints...)...)
	return codec
}

// @title           Nudgebee Runbook API
// @version         1.0
// @description     Runbook server — manages workflows, executions, configs, approvals, and RPC action entry points for Nudgebee. Docs are auto-merged: handlers with godoc annotations get rich entries; everything else is stubbed from the gin route table.
// @BasePath        /
// @securityDefinitions.apikey ActionToken
// @in              header
// @name            X-ACTION-TOKEN
// @description     Internal service-to-service auth token. Default header name (configurable via `action_api_server_token_header`); value is the `action_api_server_token` config value.
func main() {
	logger := newLogger()
	slog.SetDefault(logger)
	if err := config.LoadError(); err != nil {
		slog.Error("invalid configuration; refusing to start", "error", err)
		os.Exit(1)
	}
	config.LogSecurityWarnings()
	common.LogEncryptionKeyFingerprints()

	allowedCIDRs, err := safehttp.SetAllowedCIDRs(config.Config.TaskAllowedCIDRs)
	if err != nil {
		slog.Error("main: invalid runbook_server_task_allowed_cidrs", "error", err)
		return
	}
	if len(allowedCIDRs) > 0 {
		slog.Warn("main: network tasks may reach operator-allowed private ranges", "cidrs", allowedCIDRs)
	}

	tp, mp, err := initOtel()
	if err != nil {
		slog.Error(err.Error())
		return
	}
	defer func() {
		tpSdk, ok := tp.(*sdktrace.TracerProvider)
		if ok {
			if err := tpSdk.Shutdown(context.Background()); err != nil {
				slog.Error(fmt.Sprintf("main: error shutting down tracer provider: %v", err))
			}
		}
		mpSdk, ok := mp.(*sdkmetric.MeterProvider)
		if ok {
			if err := mpSdk.Shutdown(context.Background()); err != nil {
				slog.Error(fmt.Sprintf("main: error shutting down meter provider: %v", err))
			}
		}
	}()

	if config.Config.WorkflowServerToken == "" {
		slog.Error("WORKFLOW_SERVER_TOKEN is not set; refusing to start. Every caller must authenticate with it (the Helm chart generates one).")
		os.Exit(1)
	}

	if config.Config.RunbookServerDBUrl == "" {
		slog.Info("DATABASE_URL environment variable not set, using default")
	}

	dbStore, err := storage.NewWorkflowDao()
	if err != nil {
		slog.Error("unable to create DB store", "error", err)
		os.Exit(1)
	}

	// Initialize TaskRegistry after dbStore is available
	taskRegistry := tasks.NewInitializedTaskRegistry()

	configService, err := configSvc.NewService()
	if err != nil {
		slog.Error("unable to create config service", "error", err)
		os.Exit(1)
	}

	// Initialize Event Registry
	eventRegistry := events.NewEventRegistry(dbStore, logger)

	// First, create the temporal client and data converter
	temporalGRPCAddress := config.Config.TemporalGRPCAddress
	if temporalGRPCAddress == "" {
		temporalGRPCAddress = "localhost:7233" // Default Temporal gRpc address
	}
	// Codec order matters: CodecDataConverter applies codecs in reverse on
	// Encode and forward on Decode. Listing encryption first (compression
	// second) yields compress-then-encrypt on write and decrypt-then-decompress
	// on read — compressing before encryption preserves the compression ratio.
	codecs := []converter.PayloadCodec{}
	encCodec := buildEncryptionCodec()
	if encCodec != nil {
		codecs = append(codecs, encCodec)
	}
	codecs = append(codecs, workflow.NewCompressionCodec(1024)) // Compress payloads larger than 1KB
	dc := converter.NewCodecDataConverter(
		converter.GetDefaultDataConverter(),
		codecs...,
	)
	temporalOptions := client.Options{
		HostPort:      temporalGRPCAddress,
		DataConverter: dc,
		// Route Temporal SDK logs through the service's structured slog logger
		// (JSON to stdout) instead of the SDK's plaintext default, so worker/
		// workflow lines are parseable in Loki alongside the rest of the service.
		Logger: tlog.NewStructuredLogger(logger),
		// Carry the W3C trace context through workflow/activity headers so a
		// distributed trace entering via MQ or HTTP survives the durable
		// execution and reaches activities' outbound calls (see internal/tracing).
		ContextPropagators: []temporalworkflow.ContextPropagator{tracing.NewPropagator()},
		ConnectionOptions: client.ConnectionOptions{
			DialOptions: []grpc.DialOption{
				grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64 * 1024 * 1024)),
			},
		},
	}
	temporalClient, err := waitForTemporal(temporalStartupWait, time.Second,
		func() (client.Client, error) { return client.Dial(temporalOptions) },
		namespaceReady(temporalOptions.Namespace),
	)
	if err != nil {
		slog.Error("unable to create Temporal client", "waited", temporalStartupWait, "error", err)
		os.Exit(1)
	}
	defer temporalClient.Close()

	// Initialize Optimizer Service
	optimizerDao, err := storage.NewOptimizerDao()
	if err != nil {
		slog.Error("unable to create optimizer dao", "error", err)
		os.Exit(1)
	}
	optimizerService := optimizer.NewService(optimizerDao, temporalClient)

	// Ensure Temporal Schedules exist for all active optimizations (Migration/Sync)
	if config.Config.OptimizationEnabled {
		go func() {
			if err := optimizerService.SyncSchedules(context.Background()); err != nil {
				slog.Error("failed to sync optimizer schedules", "error", err)
			}
		}()
	}

	// Process-wide, and only honoured before the first worker is created.
	if size := config.Config.TemporalStickyCacheSize; size > 0 {
		worker.SetStickyWorkflowCacheSize(size)
		slog.Info("temporal sticky workflow cache size set", "size", size)
	}
	startPprofServer(config.Config.PprofAddress)
	executor, err := workflow.NewWorkflowExecutor(dbStore, configService, temporalClient, dc)
	if err != nil {
		slog.Error("unable to create workflow executor", "error", err)
		os.Exit(1)
	}

	// Initialize template store
	templateStore, err := storage.NewWorkflowTemplateDao()
	if err != nil {
		slog.Error("unable to create template store", "error", err)
		os.Exit(1)
	}

	// Build the system-template source + syncer (multi-source loading). Constructed
	// regardless of the enabled flag so the admin force-sync RPC always has a syncer;
	// the periodic ticker below only starts when sync is enabled.
	var templateSyncer *templatesource.Syncer
	if templateSource, srcErr := templatesource.NewSourceFromConfig(); srcErr != nil {
		slog.Error("unable to create template source, template sync disabled", "error", srcErr)
	} else {
		templateSyncer = templatesource.NewSyncer(templateStore, templateSource, logger, config.Config.RunbookServerTemplateSyncDeactivateMissing)
	}

	// Create workflow service now
	workflowService := workflow.NewService(temporalClient, dbStore, dc, taskRegistry, executor, configService, templateStore)

	// MQ consumers only register a supervisor here: connecting, and rebuilding after
	// any broker restart, happens in the background ("rbmq: consumer running"), so a
	// broker that is down at boot is picked up once it answers. Registration fails
	// only if the queue already has a consumer (e.g. both configured to one queue).

	// Initialize and start Event Consumer
	// The consumer registers now so its queue exists, but each message waits
	// for the registry's first load (started below) before it is matched.
	eventConsumer := events.NewConsumer(eventRegistry, workflowService, logger,
		time.Duration(config.Config.RunbookServerEventTriggerRetryWindowSeconds)*time.Second)
	events.RegisterRegistryReadyGauge(eventRegistry)
	eventQueue := config.Config.RabbitMqRunbookEventQueue
	if eventQueue == config.LegacyRunbookEventQueue {
		// Declaring the old name durable would fail; keep it as it was.
		slog.Warn("event consumer configured with the legacy non-durable queue; events in it are lost if RabbitMQ restarts", "queue", eventQueue)
		if err := eventConsumer.Start(config.Config.RabbitMqRunbookEventExchange, config.Config.RabbitMqRunbookEventRoutingKey, eventQueue); err != nil {
			slog.Error("failed to register event consumer, continuing without it", "error", err)
		}
	} else {
		if err := eventConsumer.Start(config.Config.RabbitMqRunbookEventExchange, config.Config.RabbitMqRunbookEventRoutingKey, eventQueue, common.MqConsumeWithDurableQueue()); err != nil {
			slog.Error("failed to register event consumer, continuing without it", "error", err)
		}
		// Move the exchange binding off the old non-durable queue, process
		// what is left in it, then delete it.
		go common.MqRetireQueue(context.Background(), config.Config.RabbitMqRunbookEventExchange, config.Config.RabbitMqRunbookEventRoutingKey,
			config.LegacyRunbookEventQueue, eventQueue, eventConsumer.ProcessMessage)
	}

	// Resume llm.event_investigate activities when llm-server signals completion.
	// Failure to register is non-fatal — workflows fall back to activity timeout.
	investigationCompletionConsumer := events.NewInvestigationCompletionConsumer(temporalClient, logger,
		time.Duration(config.Config.RunbookServerEventTriggerRetryWindowSeconds)*time.Second)
	if err := investigationCompletionConsumer.Start(); err != nil {
		slog.Error("failed to register investigation completion consumer, continuing without it", "error", err)
	}

	// Register tasks with the worker
	taskWorker := executor.GetWorker()
	secretLoader := workflow.StepSecretLoader(configService)
	for _, task := range taskRegistry.ListTasks() { // Use the new ListTasks with taskRegistry
		wrapper := &tasks.TaskWrapper{Task: task, TemporalClient: executor.GetClient(), Store: dbStore, Converter: dc, Secrets: secretLoader}
		taskWorker.RegisterActivityWithOptions(wrapper.Execute, activity.RegisterOptions{
			Name: task.GetName(),
		})
	}

	go func() {
		if err := executor.Start(); err != nil {
			slog.Error("unable to start workflow executor", "error", err)
			os.Exit(1)
		}
	}()
	defer executor.Stop()

	// --- System Worker Setup ---
	systemWorker := worker.New(temporalClient, system.SystemTaskQueue, worker.Options{
		// Stamp trace_id/span_id (carried by tracing.Propagator) onto every
		// workflow/activity logger so their lines correlate in Loki.
		Interceptors: []interceptor.WorkerInterceptor{tracing.NewLogInterceptor()},
	})
	systemActivities := system.NewSystemActivities(dbStore)
	systemWorker.RegisterActivityWithOptions(systemActivities.CleanupExpiredStateActivity, activity.RegisterOptions{
		Name: system.CleanupExpiredStateActivityName,
	})
	systemWorker.RegisterActivityWithOptions(systemActivities.CronWebhookActivity, activity.RegisterOptions{
		Name: system.CronWebhookActivityName,
	})
	systemWorker.RegisterWorkflow(system.SystemCleanupWorkflow)
	systemWorker.RegisterWorkflow(system.CronWebhookWorkflow)
	systemWorker.RegisterActivityWithOptions(systemActivities.SystemJobActivity, activity.RegisterOptions{
		Name: system.JobActivityName,
	})
	systemWorker.RegisterWorkflow(system.SystemJobWorkflow)

	// Template sync runs as a Temporal-scheduled workflow on the system queue.
	if templateSyncer != nil {
		systemWorker.RegisterWorkflow(templatesource.TemplateSyncWorkflow)
		systemWorker.RegisterActivityWithOptions(
			templatesource.NewSyncActivities(templateSyncer).TemplateSyncActivity,
			activity.RegisterOptions{Name: templatesource.TemplateSyncActivityName},
		)
	}

	go func() {
		if err := systemWorker.Run(worker.InterruptCh()); err != nil {
			slog.Error("unable to start system worker", "error", err)
			os.Exit(1)
		}
	}()
	defer systemWorker.Stop()

	// --- Optimizer Worker Setup ---
	if config.Config.OptimizationEnabled {
		optimizerActivities := optimizer.NewActivities(optimizerService, optimizerDao)
		optimizerWorker := worker.New(temporalClient, workflow.OptimizerTaskQueue, worker.Options{
			// Stamp trace_id/span_id (carried by tracing.Propagator) onto every
			// workflow/activity logger so their lines correlate in Loki.
			Interceptors: []interceptor.WorkerInterceptor{tracing.NewLogInterceptor()},
		})
		optimizerWorker.RegisterWorkflow(workflow.OptimizerWorkflow)
		optimizerWorker.RegisterActivityWithOptions(optimizerActivities.GenerateTasksActivity, activity.RegisterOptions{Name: workflow.GenerateTasksActivityName})
		optimizerWorker.RegisterActivityWithOptions(optimizerActivities.ExecuteTaskActivity, activity.RegisterOptions{Name: workflow.ExecuteTaskActivityName})
		optimizerWorker.RegisterActivityWithOptions(optimizerActivities.CompleteAutoOptimizeActivity, activity.RegisterOptions{Name: workflow.CompleteAutoOptimizeActivityName})
		optimizerWorker.RegisterActivityWithOptions(optimizerActivities.CollectPRResultsActivity, activity.RegisterOptions{Name: workflow.CollectPRResultsActivityName})
		optimizerWorker.RegisterActivityWithOptions(optimizerActivities.NotifyPRsReadyActivity, activity.RegisterOptions{Name: workflow.NotifyPRsReadyActivityName})

		go func() {
			if err := optimizerWorker.Run(worker.InterruptCh()); err != nil {
				slog.Error("unable to start optimizer worker", "error", err)
				os.Exit(1)
			}
		}()
		defer optimizerWorker.Stop()
	}

	// --- System Schedule Setup ---
	go func() {
		// Load cron triggers from embedded YAML config (similar to RPC cron_triggers.yaml)
		cronTriggers, err := system.LoadCronTriggers()
		if err != nil {
			slog.Warn("Failed to load cron triggers, continuing without cron schedules", "error", err)
			cronTriggers = nil
		}

		sysManager := system.NewSystemJobManager(temporalClient, slog.Default())
		// Never exit on failure here. On an existing install the schedules are
		// already in Temporal, so a failed pass only delays spec updates (and the
		// background retry below still creates missing ones); a restart cannot fix a schedule wedged on the Temporal side and just
		// crash-loops the pod (#37137, and again when cron-slo-execute's
		// scheduler workflow stalled after Postgres connection exhaustion).
		ensureErr := sysManager.EnsureSchedules(context.Background(), cronTriggers)

		// Ensure Search Attributes
		// This might fail if the user (temporal client) doesn't have permissions (e.g. generic worker vs admin).
		// We log warn but don't exit, as they might already exist.
		if err := system.EnsureSearchAttributes(context.Background(), temporalClient, slog.Default(), "default"); err != nil {
			slog.Warn("Failed to ensure search attributes (this is expected if not admin)", "error", err)
		}

		for backoff := 30 * time.Second; ensureErr != nil; backoff = min(backoff*2, 10*time.Minute) {
			slog.Error("failed to ensure system schedules, retrying in background", "retry_in", backoff, "error", ensureErr)
			time.Sleep(backoff)
			ensureErr = sysManager.EnsureSchedules(context.Background(), cronTriggers)
		}
	}()
	// ---------------------------

	var tracer = otel.Tracer(config.SERVICE_NAME)
	var meter = otel.Meter(config.SERVICE_NAME)
	// Start the web server
	s := api.NewServerWithObservability(nil, configService, &tracer, &meter)

	s.SetWorkflowService(workflowService)
	if encCodec != nil {
		s.SetScheduleResealer(workflow.NewScheduleResealer(temporalClient.ScheduleClient(), encCodec))
	}
	s.SetOptimizerService(optimizerService)
	if templateSyncer != nil {
		s.SetTemplateSyncer(templateSyncer)
	}

	// Create a context that can be cancelled
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start Event Registry Sync
	go eventRegistry.StartSync(ctx, time.Duration(config.Config.RunbookServerEventSyncIntervalSeconds)*time.Second)

	// Start Recommendation Poller for optimization triggers
	pollInterval := time.Duration(config.Config.OptimizationRecommendationPollIntervalSeconds) * time.Second
	recommendationPoller := events.NewRecommendationPoller(dbStore, eventRegistry, workflowService, logger, pollInterval,
		time.Duration(config.Config.OptimizationStartupLookbackSeconds)*time.Second)
	go recommendationPoller.Start(ctx)

	// Ensure the Temporal Schedule that drives periodic template sync (opt-in).
	if templateSyncer != nil && config.Config.RunbookServerTemplateSyncEnabled {
		if err := templatesource.EnsureSchedule(context.Background(), temporalClient, config.Config.RunbookServerTemplateSyncCron, system.SystemTaskQueue); err != nil {
			slog.Error("failed to ensure template-sync schedule", "error", err)
		} else {
			slog.Info("template-sync schedule ensured", "cron", config.Config.RunbookServerTemplateSyncCron, "source", config.Config.RunbookServerTemplateSource)
		}
	}

	// Listen for OS signals
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		sig := <-sigChan
		slog.Info("Received signal, shutting down...", "signal", sig)
		cancel()
	}()

	apiPort := config.Config.APIPort
	apiAddress := ":" + apiPort

	// Start the server in a goroutine
	go func() {
		slog.Info("Attempting to start web server...", "address", apiAddress)
		if err := s.Start(apiAddress); err != nil {
			slog.Info("web server stopped with error", "error", err)
		} else {
			slog.Info("web server started successfully (should not happen if ListenAndServe blocks)")
		}
	}()

	// Wait for the context to be cancelled
	<-ctx.Done()

	// Give the server some time to gracefully shut down
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()

	if err := s.Shutdown(shutdownCtx); err != nil {
		slog.Error("server shutdown failed", "error", err)
		os.Exit(1)
	}
	slog.Info("server gracefully stopped")
}
