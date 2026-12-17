package execution

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/chrismatix/grog/internal/caching"
	"github.com/chrismatix/grog/internal/config"
	"github.com/chrismatix/grog/internal/console"
	"github.com/chrismatix/grog/internal/dag"
	"github.com/chrismatix/grog/internal/hashing"
	"github.com/chrismatix/grog/internal/label"
	"github.com/chrismatix/grog/internal/model"
	"github.com/chrismatix/grog/internal/output"
	"github.com/chrismatix/grog/internal/output/handlers"
	"github.com/chrismatix/grog/internal/output/push"
	"github.com/chrismatix/grog/internal/proto/gen"
	"github.com/chrismatix/grog/internal/worker"

	tea "github.com/charmbracelet/bubbletea"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/encoding/protojson"
)

type CommandError struct {
	TargetLabel label.TargetLabel
	ExitCode    int
	Output      string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("target %s failed with exit code %d: %s", e.TargetLabel, e.ExitCode, e.Output)
}

type Executor struct {
	targetCache        *caching.TargetResultCache
	taintStore         *caching.TaintStore
	registry           *output.Registry
	pusher             *push.Pusher
	graph              *dag.DirectedTargetGraph
	failFast           bool
	enableCache        bool
	loadOutputsMode    config.LoadOutputsMode
	targetHasher       *hashing.TargetHasher
	streamLogsToggle   *console.StreamLogsToggle
	coordinator        *PoolCoordinator
	scheduler          *Scheduler
	cacheWriter        *CacheWriter
	asyncWaitTime      time.Duration
	deferAsyncWait     bool
	asyncDrained       bool
	rerunGroup         singleflight.Group
	resourceManager    *ResourceManager
	environmentManager *EnvironmentManager
}

func NewExecutor(
	targetCache *caching.TargetResultCache,
	taintStore *caching.TaintStore,
	registry *output.Registry,
	pusher *push.Pusher,
	graph *dag.DirectedTargetGraph,
	failFast bool,
	streamLogs bool,
	enableCache bool,
	loadOutputsMode config.LoadOutputsMode,
) *Executor {
	return &Executor{
		targetCache:        targetCache,
		taintStore:         taintStore,
		registry:           registry,
		pusher:             pusher,
		graph:              graph,
		failFast:           failFast,
		enableCache:        enableCache,
		loadOutputsMode:    loadOutputsMode,
		targetHasher:       hashing.NewTargetHasher(graph),
		streamLogsToggle:   console.NewStreamLogsToggle(streamLogs),
		resourceManager:    NewResourceManager(),
		environmentManager: NewEnvironmentManager(),
	}
}

// Execute executes the targets in the given graph and returns the completion map.
func (e *Executor) Execute(ctx context.Context) (dag.CompletionMap, error) {
	numWorkers := config.Global.NumWorkers
	numAsyncWriters := config.Global.NumAsyncWriters
	if numAsyncWriters < 1 {
		numAsyncWriters = numWorkers * 3
	}
	stdLogger := console.GetLogger(ctx)

	ctx = console.WithStreamLogsToggle(ctx, e.streamLogsToggle)

	// Include extra args in target hashes so that different "--" flags bust the cache
	if extraArgs := ExtraArgsFromContext(ctx); len(extraArgs) > 0 {
		e.targetHasher.SetExtraArgs(extraArgs)
	}

	ctx, program, sendMsg := console.StartTaskUI(ctx)
	defer func(p *tea.Program) {
		err := p.ReleaseTerminal()
		if err != nil {
			stdLogger.Errorf("error releasing terminal: %v", err)
		}
	}(program)
	defer program.Quit()

	// Get selected nodes and create a ResultLogger covering every selected
	// target so that build and test completion lines render as one aligned
	// table.
	selectedNodes := e.graph.GetSelectedNodes()
	selectedNodeCount := len(selectedNodes)

	var targetLabels []string
	for _, node := range selectedNodes {
		if _, ok := node.(*model.Target); ok {
			targetLabels = append(targetLabels, node.GetLabel().String())
		}
	}

	resultLogger := console.NewResultLogger(targetLabels, 0) // 0 means use default terminal width
	ctx = context.WithValue(ctx, console.ResultLoggerKey{}, resultLogger)

	coordinator := NewPoolCoordinator(stdLogger, numWorkers, numAsyncWriters, sendMsg, selectedNodeCount)
	coordinator.StartTaskWorkers(ctx)
	// The task pool is only used during the DAG walk below; shutting it down
	// here (LIFO after the walker returns) is safe. The I/O pool, however,
	// must stay alive until drainAsyncWrites runs — callers that set
	// DeferAsyncWait (e.g. `grog run` with load_outputs=minimal) may submit
	// further cache writes from post-build work after Execute returns.
	defer coordinator.TaskPool().Shutdown()
	e.coordinator = coordinator
	e.scheduler = NewScheduler(coordinator.TaskPool())

	ioContext := context.WithoutCancel(ctx)
	coordinator.StartIOWorkers(ioContext)
	e.cacheWriter = NewCacheWriter(e.targetCache, coordinator.IOPool(), config.Global.AsyncCacheWrites, ioContext)

	// walkCallback will be called at max parallelism by the graph walker
	walkCallback := func(ctx context.Context, node model.BuildNode) (dag.CacheResult, error) {
		if environment, ok := node.(*model.Environment); ok {
			return dag.CacheHit, e.targetHasher.SetEnvironmentIdentityHash(environment)
		}
		target, ok := node.(*model.Target)
		if !ok {
			// Aliases complete trivially; resources and environments start
			// lazily when the first dependent target executes, so fully
			// cached builds never pay for a start.
			return dag.CacheHit, nil
		}

		// get any possible bin tools that the node may use
		binTools, err := e.getBinToolPaths(target)
		if err != nil {
			return dag.CacheMiss, err
		}

		outputIdentifiers := e.getDependencyOutputIdentifiers(target)
		transitiveOutputs := e.getTransitiveOutputs(target)
		taggedOutputs := e.getTransitiveOutputsByTag(target)

		hashStart := time.Now()
		err = e.targetHasher.SetTargetChangeHash(target)
		target.HashDuration = time.Since(hashStart)
		if err != nil {
			return dag.CacheMiss, err
		}

		queuedAt := time.Now()
		// taskFunc will be run in the worker pool, gated by the scheduler on
		// any concurrency group membership.
		taskFunc := e.getTaskFunc(ctx, target, binTools, outputIdentifiers, transitiveOutputs, taggedOutputs, queuedAt)
		return e.scheduler.Schedule(ctx, target, taskFunc)
	}

	walker := dag.NewWalker(e.graph, walkCallback, e.failFast)
	completionMap, err := walker.Walk(ctx)

	// Emit any buffered per-target result lines (deterministic mode only;
	// otherwise they were streamed as targets completed).
	resultLogger.Flush(stdLogger)

	// Tear down started environments and resources even when the build was
	// interrupted, hence the non-cancellable context.
	e.environmentManager.TeardownAll(context.WithoutCancel(ctx))
	e.resourceManager.TeardownAll(context.WithoutCancel(ctx))

	// Drain the I/O pool before returning, but only if the build was not
	// interrupted and the caller hasn't opted to wait itself. Async cache
	// writes use a non-cancellable context so they can outlive the build,
	// but we must not block an interrupted shutdown on slow remote uploads.
	if ctx.Err() == nil && !e.deferAsyncWait {
		e.drainAsyncWrites()
	} else if ctx.Err() != nil {
		// Build was interrupted — release I/O workers so the process can exit.
		coordinator.IOPool().Shutdown()
	}

	return completionMap, err
}

// DeferAsyncWait opts out of the implicit cache-write wait in Execute so the
// caller can run other work in parallel with uploads, then call
// WaitForAsyncWrites when ready.
func (e *Executor) DeferAsyncWait() {
	e.deferAsyncWait = true
}

// WaitForAsyncWrites blocks until all outstanding async cache writes complete,
// recording the elapsed time as AsyncWaitTime. Idempotent — safe to call
// whether or not Execute already waited. Logs a status line when writes are
// still in flight so the user understands the wait.
func (e *Executor) WaitForAsyncWrites(ctx context.Context) {
	if e.asyncDrained || e.cacheWriter == nil || ctx.Err() != nil {
		return
	}
	if e.cacheWriter.HasPendingWrites() {
		console.GetLogger(ctx).Infof("Waiting for cache writes to finish in the background...")
	}
	e.drainAsyncWrites()
}

func (e *Executor) drainAsyncWrites() {
	waitStart := time.Now()
	e.cacheWriter.Wait()
	// All pending writes are done — release the I/O workers. Shutdown is
	// idempotent, so calling this again from a subsequent WaitForAsyncWrites
	// is harmless.
	e.coordinator.IOPool().Shutdown()
	e.asyncWaitTime = time.Since(waitStart)
	e.asyncDrained = true
}

// AsyncWaitTime returns the wall-clock time spent waiting for the async I/O
// pool to drain after the DAG walk completed. Zero when async writes are
// disabled or the build was interrupted.
func (e *Executor) AsyncWaitTime() time.Duration {
	return e.asyncWaitTime
}

// getBinToolPaths From all the direct dependencies of a target, get their bin_output if defined.
func (e *Executor) getBinToolPaths(target *model.Target) (BinToolMap, error) {
	deps := e.graph.GetTargetDependencies(target)

	binTools := make(map[string]string, 0)
	for _, dep := range deps {
		if dep.HasBinOutput() {
			// Say a target in pkg foo/bar defines a bin output pointing to ../dist/bin.exe
			// then we want to resolve it to /workspace_path/foo/dist/bin.exe
			binToolPath := filepath.ToSlash(config.GetPathAbsoluteToWorkspaceRoot(filepath.Join(dep.Label.Package, dep.BinOutput.Identifier)))

			binTools[dep.Label.String()] = binToolPath
			// If the dependency is in the same package we want to allow the shorthand
			// syntax for invoking the tool, i.e. $(bin :tool)
			if dep.Label.Package == target.Label.Package {
				binTools[":"+dep.Label.Name] = binToolPath
			}
			// Likewise allow for the //foo:foo -> //foo shorthand
			if dep.Label.CanBeShortened() {
				binTools["//"+dep.Label.Package] = binToolPath
			}
		}
	}
	return binTools, nil
}

// getTargetEnvironment returns the environment the target's command runs in,
// or nil when it runs on the host.
func (e *Executor) getTargetEnvironment(target *model.Target) *model.Environment {
	if target.Environment == nil {
		return nil
	}
	environment, _ := e.graph.GetNodes()[*target.Environment].(*model.Environment)
	return environment
}

// getDependencyOutputIdentifiers builds the output map available to the shell
// helper functions for a target's direct dependencies.
func (e *Executor) getDependencyOutputIdentifiers(target *model.Target) OutputIdentifierMap {
	deps := e.graph.GetTargetDependencies(target)
	outputIdentifiers := make(OutputIdentifierMap, 0)

	for _, dep := range deps {
		depOutputs := getTargetOutputIdentifiers(dep)
		if len(depOutputs) == 0 {
			continue
		}

		outputIdentifiers[dep.Label.String()] = depOutputs
		if dep.Label.Package == target.Label.Package {
			outputIdentifiers[":"+dep.Label.Name] = depOutputs
		}
		if dep.Label.CanBeShortened() {
			outputIdentifiers["//"+dep.Label.Package] = depOutputs
		}
	}

	return outputIdentifiers
}

// getTransitiveOutputs walks the full ancestor graph of the given target and
// returns a deduplicated list of all output identifiers produced by every
// transitive dependency, regardless of tags.
func (e *Executor) getTransitiveOutputs(target *model.Target) []string {
	ancestors := e.graph.GetAncestors(target)
	var result []string
	seen := make(map[string]bool)

	for _, ancestor := range ancestors {
		ancestorTarget, ok := ancestor.(*model.Target)
		if !ok {
			continue
		}
		for _, out := range getTargetOutputIdentifiers(ancestorTarget) {
			if !seen[out] {
				seen[out] = true
				result = append(result, out)
			}
		}
	}
	return result
}

// getTransitiveOutputsByTag walks the full ancestor graph of the given target,
// collects outputs from ancestors that carry at least one tag, and returns
// them bucketed by tag. Outputs are deduplicated per tag. Ancestors without
// tags or without outputs are silently skipped.
func (e *Executor) getTransitiveOutputsByTag(target *model.Target) TransitiveTaggedOutputs {
	ancestors := e.graph.GetAncestors(target)
	result := make(TransitiveTaggedOutputs)
	seen := make(map[string]map[string]bool) // tag → set of output identifiers

	for _, ancestor := range ancestors {
		ancestorTarget, ok := ancestor.(*model.Target)
		if !ok {
			continue
		}
		outputs := getTargetOutputIdentifiers(ancestorTarget)
		if len(outputs) == 0 {
			continue
		}
		for _, tag := range ancestorTarget.Tags {
			if seen[tag] == nil {
				seen[tag] = make(map[string]bool)
			}
			for _, out := range outputs {
				if !seen[tag][out] {
					seen[tag][out] = true
					result[tag] = append(result[tag], out)
				}
			}
		}
	}
	return result
}

func getTargetOutputIdentifiers(target *model.Target) []string {
	var identifiers []string
	for _, targetOutput := range target.AllOutputs() {
		if !targetOutput.IsSet() {
			continue
		}
		if targetOutput.Type == string(handlers.FileHandler) || targetOutput.Type == string(handlers.DirHandler) {
			workspaceRelativePath := filepath.Join(target.Label.Package, targetOutput.Identifier)
			identifiers = append(identifiers, filepath.ToSlash(config.GetPathAbsoluteToWorkspaceRoot(workspaceRelativePath)))
			continue
		}
		identifiers = append(identifiers, targetOutput.Identifier)
	}
	return identifiers
}

func (e *Executor) getTaskFunc(
	ctx context.Context,
	target *model.Target,
	binToolPaths BinToolMap,
	outputIdentifiers OutputIdentifierMap,
	transitiveOutputs []string,
	taggedOutputs TransitiveTaggedOutputs,
	queuedAt time.Time,
) worker.TaskFunc[dag.CacheResult] {
	return func(update worker.StatusFunc) (dag.CacheResult, error) {
		startTime := time.Now()
		target.StartTime = startTime
		target.QueueWait = startTime.Sub(queuedAt)

		logger := console.GetLogger(ctx)
		update(worker.Status(fmt.Sprintf("%s: checking cache", target.Label)))

		cacheCheckStart := time.Now()
		targetResult, err := e.targetCache.Load(ctx, target.ChangeHash)
		if err != nil && logger.DebugEnabled() {
			// TODO distinguish between NotFound and cache backend errors.
			logger.Debugf("failed to check target %s cache: %v", target.Label, err)
		}
		target.HasCacheHit = targetResult != nil
		if logger.DebugEnabled() {
			logger.Debugf("%s: loaded target result %s", target.Label, formatTargetResultForDebug(targetResult))
		}

		outputCheckErr := runOutputChecks(ctx, target, binToolPaths, outputIdentifiers, nil)
		if outputCheckErr != nil {
			logger.Debugf("running target due to output check error: %v", outputCheckErr)
		}

		// Check if the target is tainted
		isTainted, taintedErr := e.taintStore.IsTainted(ctx, target.Label)
		if taintedErr != nil {
			logger.Errorf("Failed to check if target %s is tainted: %v", target.Label, taintedErr)
		}
		target.CacheCheckTime = time.Since(cacheCheckStart)

		if isTainted {
			logger.Debugf("running target %s due to being tainted", target.Label)
		}

		// Process a cache hit if:
		// - The target result was loaded (HasCacheHit)
		// - The target is not tainted (!isTainted)
		// - The target does not have no-cache set (!target.SkipsCache)
		// - The cache is enabled (enableCache)
		if target.HasCacheHit && !isTainted && !target.SkipsCache() && e.enableCache {
			if e.loadOutputsMode == config.LoadOutputsMinimal {
				// Important: Set the output hash so that descendants can compute their change hashes
				target.OutputHash = targetResult.OutputHash
				update(worker.Status(fmt.Sprintf("%s: cache hit, skipping output load (load_outputs=minimal)", target.Label)))
				logger.Debugf("%s: cache hit. skipped loading %s because load_ outputs=minimal", target.Label, console.FCountOutputs(len(target.AllOutputs())))
				// Pushes read the image from the cache rather than from the
				// loaded outputs, so --push still has to run for a target
				// whose outputs we deliberately never load.
				e.pushCachedTarget(ctx, target, targetResult, worker.NewProgressTracker(
					fmt.Sprintf("%s: pushing", target.Label), 0, update,
				))
				logTargetCached(ctx, logger, target, float64(targetResult.ExecutionDurationMillis)/1000)
				return dag.CacheHit, nil
			}

			update(worker.Status(fmt.Sprintf("%s: cache hit, loading %s", target.Label, console.FCountOutputs(len(target.AllOutputs())))))
			progress := worker.NewProgressTracker(
				fmt.Sprintf("%s: loading %s", target.Label, console.FCountOutputs(len(target.AllOutputs()))),
				0,
				update,
			)

			outputLoadStart := time.Now()
			loadingErr := e.registry.LoadOutputs(ctx, target, targetResult, progress)
			target.OutputLoadTime = time.Since(outputLoadStart)
			target.CacheTime += target.OutputLoadTime
			if loadingErr != nil {
				// Don't return so that we instead break out and continue executing the target
				logger.Errorf("%s re-running due to output loading failure: %v", target.Label, loadingErr)
			} else {
				e.pushCachedTarget(ctx, target, targetResult, progress)
				// Log the cached execution time recorded when the target was
				// originally built, not the (near-zero) cache-load time.
				logTargetCached(ctx, logger, target, float64(targetResult.ExecutionDurationMillis)/1000)
				return dag.CacheHit, nil
			}
		}

		if !target.HasCacheHit {
			logger.Debugf("running target %s due to cache miss", target.Label)
		}
		if outputCheckErr != nil {
			logger.Debugf("running target %s due to output check error", target.Label)
		}

		if e.loadOutputsMode == config.LoadOutputsMinimal {
			update(worker.Status(fmt.Sprintf("%s: loading dependency outputs (load_outputs=minimal)", target.Label)))
			depLoadStart := time.Now()
			if loadDepsErr := e.LoadDependencyOutputs(ctx, target, update); loadDepsErr != nil {
				return dag.CacheMiss, fmt.Errorf("failed to load dependency outputs for target %s: %w", target.Label, loadDepsErr)
			}
			target.DepLoadTime = time.Since(depLoadStart)
		}

		return e.executeTarget(ctx, target, binToolPaths, outputIdentifiers, transitiveOutputs, taggedOutputs, update, isTainted)
	}
}

// pushCachedTarget ships a cache-hit target's oci_push destinations. Push
// failures belong in the end-of-build summary, so they must not turn a cache
// hit into a re-run; only a malformed oci_push map is worth logging here.
func (e *Executor) pushCachedTarget(
	ctx context.Context,
	target *model.Target,
	targetResult *gen.TargetResult,
	progress *worker.ProgressTracker,
) {
	if err := e.pusher.PushFromCache(ctx, target, targetResult, progress); err != nil {
		console.GetLogger(ctx).Errorf("%s: %v", target.Label, err)
	}
}

func formatTargetResultForDebug(targetResult *gen.TargetResult) string {
	if targetResult == nil {
		return "<nil>"
	}

	marshalledResult, err := protojson.MarshalOptions{
		EmitUnpopulated: true,
		UseProtoNames:   true,
	}.Marshal(targetResult)
	if err != nil {
		return fmt.Sprintf("%v", targetResult)
	}

	return string(marshalledResult)
}

// logTargetBuilt logs a freshly built/passed target, dispatching to the test
// or build wording based on the target kind.
func logTargetBuilt(ctx context.Context, logger *console.Logger, target *model.Target, seconds float64) {
	resultLogger := console.GetResultLogger(ctx)
	if resultLogger == nil {
		return
	}
	if target.IsTest() {
		resultLogger.LogTestPassed(logger, target.Label.String(), seconds)
	} else {
		resultLogger.LogBuilt(logger, target.Label.String(), seconds)
	}
}

// logTargetCached logs a cache-hit target, dispatching to the test or build
// wording based on the target kind. seconds is the execution time recorded when
// the target was originally built, not the cache-load time.
func logTargetCached(ctx context.Context, logger *console.Logger, target *model.Target, seconds float64) {
	resultLogger := console.GetResultLogger(ctx)
	if resultLogger == nil {
		return
	}
	if target.IsTest() {
		resultLogger.LogTestPassedCached(logger, target.Label.String(), seconds)
	} else {
		resultLogger.LogBuiltCached(logger, target.Label.String(), seconds)
	}
}

func (e *Executor) executeTarget(
	ctx context.Context,
	target *model.Target,
	binToolPaths BinToolMap,
	outputIdentifiers OutputIdentifierMap,
	transitiveOutputs []string,
	taggedOutputs TransitiveTaggedOutputs,
	update worker.StatusFunc,
	isTainted bool,
) (dag.CacheResult, error) {
	logger := console.GetLogger(ctx)

	startTime := time.Now()
	var err error
	var resourceEnvironment []string
	var environment *environmentStart
	if target.Command != "" {
		resourceEnvironment, err = e.resourceManager.EnsureResourcesStarted(ctx, e.graph, target, update)
		if targetEnvironment := e.getTargetEnvironment(target); err == nil && targetEnvironment != nil {
			update(worker.Status(fmt.Sprintf("%s: waiting for environment %s", target.Label, targetEnvironment.Label)))
			environment, err = e.environmentManager.EnsureStarted(ctx, targetEnvironment)
		}
		if err == nil {
			update(worker.Status(fmt.Sprintf("%s: running \"%s\"", target.Label, target.CommandEllipsis())))
			logger.Debugf("running target %s: %s", target.Label, target.CommandEllipsis())
			ociImagesBefore := e.registry.SnapshotOciImages(ctx, target)
			err = executeTarget(ctx, target, binToolPaths, outputIdentifiers, transitiveOutputs, taggedOutputs, resourceEnvironment, environment, e.streamLogsToggle.Enabled())
			if err == nil {
				e.registry.WarnOnUnproducedOciImages(ctx, target, ociImagesBefore)
			}
		}
	} else {
		logger.Debugf("skipped target %s due to no command", target.Label)
	}
	target.ExecutionTime = time.Since(startTime)
	executionTimeSeconds := target.ExecutionTime.Seconds()

	if err != nil {
		logger.Debugf("target execution returned error %s: %s", target.Label, err)
		// Cancellations should just exit the execution without a result line.
		if !errors.Is(err, context.Canceled) {
			if resultLogger := console.GetResultLogger(ctx); resultLogger != nil {
				resultLogger.LogFailed(logger, target.Label.String(), target.ExecutionTime)
			}
		}
		return dag.CacheMiss, err
	}

	// Run output checks again to see if they match now
	if outputCheckErr := runOutputChecks(ctx, target, binToolPaths, outputIdentifiers, resourceEnvironment); outputCheckErr != nil {
		return dag.CacheMiss, outputCheckErr
	}

	// Write outputs to the cache:
	logger.Debugf("writing outputs for target %s", target.Label)
	update(worker.Status(fmt.Sprintf("%s: writing outputs", target.Label)))
	err = e.OnTargetComplete(ctx, target, update)
	if err != nil {
		return dag.CacheMiss, fmt.Errorf("build completed but failed to write outputs to cache for target %s:\n%w", target.Label, err)
	}

	// Log the completion line only once the target is fully done (outputs
	// written), so the detailed lifecycle reads check → run → write → done.
	logTargetBuilt(ctx, logger, target, executionTimeSeconds)

	if isTainted {
		go func() {
			err = e.taintStore.Clear(ctx, target.Label)
			if err != nil {
				logger.Errorf("Failed to remove taint from target %s: %v", target.Label, err)
			}
		}()
	}

	return dag.CacheMiss, nil
}

// OnTargetComplete should be called when a target has completed executing
// - writes the outputs if necessary
// - computes and sets the output hash
// - writes the target result to the cache
// For no-cache targets it will set the OutputHash to the hash of the outputs.
func (e *Executor) OnTargetComplete(ctx context.Context, target *model.Target, update worker.StatusFunc) error {
	logger := console.GetLogger(ctx)
	var targetResult *gen.TargetResult
	var preparedTarget *output.PreparedTargetResult
	var err error

	if target.SkipsCache() || !e.enableCache {
		logger.Debugf("%s: skipping cache write", target.Label)
		targetResult, err = e.registry.GetNoCacheOutputHash(ctx, target)
		if err == nil {
			preparedTarget = &output.PreparedTargetResult{
				TargetResult: targetResult,
				// Nothing was staged to the cache, so oci_push has to ship the
				// image straight out of the local docker daemon.
				WritePlans: e.pusher.PlansFromDaemon(target),
			}
		}
		// TODO should we even store this in the cache given that the target
		// is no-cache? Probably fine from a user perspective
		// since it's the target cache and not the output cache
	} else if len(target.AllOutputs()) == 0 {
		// NOTE: This is a special and intentional design
		// Targets that do not have any outputs expose their own change behavior as an output
		// analogous to file_groups
		logger.Debugf("%s: no outputs to write", target.Label)
		preparedTarget = &output.PreparedTargetResult{
			TargetResult: &gen.TargetResult{
				ChangeHash:              target.ChangeHash,
				OutputHash:              target.ChangeHash,
				ExecutionDurationMillis: target.ExecutionTime.Milliseconds(),
			},
		}
	} else {
		logger.Debugf("%s: writing %d outputs", target.Label, len(target.AllOutputs()))
		progress := worker.NewProgressTracker(
			fmt.Sprintf("%s: writing %s", target.Label, console.FCountOutputs(len(target.AllOutputs()))),
			0,
			update,
		)
		outputWriteStart := time.Now()
		writeResult, writeErr := e.registry.PrepareOutputs(ctx, target, progress)
		target.OutputWriteTime = time.Since(outputWriteStart)
		target.CacheTime += target.OutputWriteTime
		if writeErr != nil {
			return writeErr
		}
		preparedTarget = writeResult

		// Appended after the cache plans so that image_id and manifest_digest
		// are populated before a push tries to source them.
		pushPlans, pushPlanErr := e.pusher.PlansFromCache(target, preparedTarget.TargetResult.GetOutputs())
		if pushPlanErr != nil {
			return pushPlanErr
		}
		preparedTarget.WritePlans = append(preparedTarget.WritePlans, pushPlans...)
	}
	if err != nil {
		return err
	}
	if preparedTarget == nil {
		return fmt.Errorf("prepared target result for %s is nil", target.Label)
	}
	targetResult = preparedTarget.TargetResult

	target.OutputsLoaded = true
	target.OutputHash = targetResult.OutputHash

	cacheWriteStart := time.Now()
	defer func() {
		target.CacheWriteTime = time.Since(cacheWriteStart)
		target.CacheTime += target.CacheWriteTime
	}()

	return e.cacheWriter.PersistPreparedTarget(ctx, target.Label.String(), preparedTarget, update)
}

// LoadDependencyOutputs is used to load the outputs of the targets that a target depends on.
// Since there is a chance that the loading will fail it needs to be able to recursively re-run targets.
// Primarily used for the load_outputs=minimal mode which will avoid loading outputs until necessary.
func (e *Executor) LoadDependencyOutputs(
	ctx context.Context,
	target *model.Target,
	update worker.StatusFunc,
) error {
	logger := console.GetLogger(ctx)
	logger.Debugf(
		"loading dependency outputs for target %s.",
		target.Label,
	)
	dependencies := e.graph.GetTargetDependencies(target)
	if environment := e.getTargetEnvironment(target); environment != nil {
		// The provider needs what the environment depends on, e.g. its image.
		dependencies = append(dependencies, e.graph.GetTargetDependencies(environment)...)
	}
	for _, dep := range dependencies {
		localDep := dep
		if localDep.OutputsLoaded {
			continue
		}

		// A dependency without outputs of its own materializes nothing, so
		// stopping at it would hide the outputs of everything behind it.
		// Depending on such an aggregator has to mean the same as depending on
		// the targets it groups.
		if len(localDep.AllOutputs()) == 0 {
			if passThroughErr := e.LoadDependencyOutputs(ctx, localDep, update); passThroughErr != nil {
				return passThroughErr
			}
		}

		targetResult, err := e.targetCache.Load(ctx, localDep.ChangeHash)

		var loadErr error
		if err == nil {
			progress := worker.NewProgressTracker(
				fmt.Sprintf("%s: loading %s", target.Label, console.FCountOutputs(len(target.AllOutputs()))),
				0,
				update,
			)
			loadErr = e.registry.LoadOutputs(ctx, localDep, targetResult, progress)
		} else {
			// Target cache not available (e.g. async cache write not yet complete).
			// Treat as a load failure so the dependency is re-built below.
			loadErr = err
		}

		if loadErr == nil && !localDep.SkipsCache() {
			continue
		}

		logger.Debugf(
			"%s: failed to load output for dependency %s (re-running): loadErr=%v no-cache=%t",
			target.Label,
			localDep.Label,
			loadErr,
			localDep.SkipsCache(),
		)

		// Multiple downstream targets may concurrently hit this branch for the
		// same dep. Without dedup, each fires its own executeTarget → its own
		// async cache write, racing on the loopback Docker tag (one Cleanup
		// removes the tag from under the others) and the GCS target-cache
		// object (concurrent writes trip the per-object 429 mutation limit).
		_, rerunErr, _ := e.rerunGroup.Do(localDep.Label.String(), func() (any, error) {
			if localDep.OutputsLoaded {
				return nil, nil
			}
			if recursiveLoadErr := e.LoadDependencyOutputs(ctx, localDep, update); recursiveLoadErr != nil {
				return nil, recursiveLoadErr
			}
			binTools, binToolErr := e.getBinToolPaths(localDep)
			if binToolErr != nil {
				return nil, binToolErr
			}
			outputIdentifiers := e.getDependencyOutputIdentifiers(localDep)
			transitiveOutputs := e.getTransitiveOutputs(localDep)
			taggedOutputs := e.getTransitiveOutputsByTag(localDep)
			update(worker.Status(fmt.Sprintf("%s: re-running dependency %s (load_outputs=minimal)", target.Label, localDep.Label)))
			if _, executionErr := e.executeTarget(ctx, localDep, binTools, outputIdentifiers, transitiveOutputs, taggedOutputs, update, false); executionErr != nil {
				return nil, executionErr
			}
			return nil, nil
		})
		if rerunErr != nil {
			return rerunErr
		}
	}

	return nil
}
