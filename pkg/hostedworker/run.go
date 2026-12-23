// Package hostedworker runs the shared worker contract for hosted execution clients.
package hostedworker

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cloud-shuttle/drover-code/internal/tools/ukc"
	"github.com/cloud-shuttle/drover-code/internal/workerclient"
)

// RunInput configures one hosted worker contract execution.
type RunInput struct {
	WorkDir      string
	DownloadDir  string
	Prompt       string
	InstanceName string
	Token        string
	Metro        string
	DefaultImage string
	ExtraEnv     map[string]string
	OnStreamLine func(string)
}

// NOTE (Option B - Warden):
// drover-code ships a default set of safe Beads (in beads/policies.jsonl) that are
// auto-discovered for the "unikernel" preset (and dev runs) when DROVER_WARDEN_BEADS_DIR
// is unset. See internal/warden/warden.go:resolveDefaultBeadsDir and the Dockerfile COPY.
// Cloud/UKC can still override for tenant-specific policies by:
//   1. Setting DROVER_WARDEN_BEADS_DIR=/warden/beads (or similar) in ExtraEnv.
//   2. Mounting the tenant/customer Beads (policies.jsonl + evals.jsonl) into the container
//      at that path (read-only volume recommended).
// The ukc-agent and drover-code entrypoints call warden.Init() which respects this env var.
// Input/Action/Output guards + unified participation in permissions.Engine are active.
// This gives semantic safety on tool args + LLM I/O for hosted jobs (earlier/lower-risk gate
// than the full Muster + Guard ReBAC binding path).

var hostLLMEnvKeys = []string{
	"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_MODEL",
	"OPENAI_API_KEY", "OPENAI_BASE_URL", "OPENAI_MODEL",
	"SGLANG_API_KEY", "SERVED_MODEL_NAME", "DROVER_LLM_PROVIDER",
	"GEMINI_API_KEY", "GEMINI_MODEL",
}

// instanceEnv builds the worker environment. ExtraEnv wins. Host provider keys
// are copied only when the job did not already supply an LLM credential, so a
// raw key on the Cloud process cannot replace the Gateway virtual key.
func instanceEnv(agentToken string, extra map[string]string) map[string]string {
	env := map[string]string{
		"AGENT_TOKEN":                   agentToken,
		"DROVER_CODE_HEADLESS":          "1",
		"DROVER_CODE_PERMISSION_PRESET": "unikernel",
	}
	for k, v := range extra {
		if strings.TrimSpace(k) != "" && v != "" {
			env[k] = v
		}
	}
	if jobHasLLM(env) {
		return env
	}
	for _, k := range hostLLMEnvKeys {
		if _, set := env[k]; set {
			continue
		}
		if v := os.Getenv(k); v != "" {
			env[k] = v
		}
	}
	return env
}

func jobHasLLM(env map[string]string) bool {
	if env["OPENAI_API_KEY"] != "" || env["ANTHROPIC_AUTH_TOKEN"] != "" || env["ANTHROPIC_API_KEY"] != "" || env["SGLANG_API_KEY"] != "" {
		return true
	}
	switch strings.ToLower(env["DROVER_LLM_PROVIDER"]) {
	case "openai", "openai-compat", "sglang", "anthropic":
		return true
	}
	return false
}

// waitForWorker is overridable in tests.
var waitForWorker = ukc.WaitForWorker

// RunOutput is the result of a hosted worker contract run.
type RunOutput struct {
	Output string
}

// hostedInstanceName uses an explicit name when the caller set one.
// Otherwise it prefixes a unix timestamp with UKC_INSTANCE_PREFIX
// (default drover-hosted-). Staging sets drover-hosted-staging-.
func hostedInstanceName(explicit string) string {
	if name := strings.TrimSpace(explicit); name != "" {
		return name
	}
	prefix := strings.TrimSpace(os.Getenv("UKC_INSTANCE_PREFIX"))
	if prefix == "" {
		prefix = "drover-hosted-"
	}
	return fmt.Sprintf("%s%d", prefix, time.Now().Unix())
}

// Run provisions a worker instance, executes the worker contract, and downloads results.
func Run(ctx context.Context, in RunInput) (RunOutput, error) {
	mgr, err := managerForRun(in)
	if err != nil {
		return RunOutput{}, err
	}
	cfg := mgr.Config()

	token, err := ukc.RandToken()
	if err != nil {
		return RunOutput{}, err
	}
	name := hostedInstanceName(in.InstanceName)

	env := instanceEnv(token, in.ExtraEnv)

	inst, err := ukc.CreateInstance(ctx, cfg, name, cfg.DefaultImage, 512, env)
	if err != nil {
		return RunOutput{}, err
	}

	// Record instance creation for lifecycle / cost tracking (structured for downstream tools)
	startedAt := time.Now().UTC().Format(time.RFC3339)
	_ = emitIfPossible(in.OnStreamLine, "status", fmt.Sprintf(`{"event":"ukc_instance_lifecycle","phase":"created","uuid":"%s","started_at":"%s"}`, inst.UUID, startedAt))

	// Robust cleanup: always attempt to delete the instance, with retries on best-effort background context.
	// This is critical for cost control and avoiding orphan instances on job failure/timeout/cancellation.
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = cleanupInstance(cleanupCtx, cfg, inst.UUID)
	}()

	baseURL, err := ukc.ResolvePublicURL(ctx, cfg, inst)
	if err != nil {
		return RunOutput{}, err
	}

	if in.DownloadDir != "" {
		_ = os.RemoveAll(in.DownloadDir)
	}

	// Watch the instance while waiting for /health so a worker that stops on
	// boot (missing image, crash) or has no edge route fails in seconds with
	// the reason, instead of after the full health timeout.
	if err := waitForWorker(ctx, cfg, inst.UUID, baseURL, token, ukc.BootWatch{
		MaxWait: 90 * time.Second,
		OnPhase: func(phase string, elapsed time.Duration) {
			_ = emitIfPossible(in.OnStreamLine, "status", fmt.Sprintf(`{"message":"worker %s","phase":"worker_%s","elapsed_ms":%d}`, phase, phase, elapsed.Milliseconds()))
		},
	}); err != nil {
		_ = emitIfPossible(in.OnStreamLine, "status", fmt.Sprintf(`{"event":"ukc_instance_lifecycle","phase":"destroyed","uuid":"%s","ended_at":"%s","reason":"error"}`, inst.UUID, time.Now().UTC().Format(time.RFC3339)))
		return RunOutput{}, fmt.Errorf("workerclient: health check: %w", err)
	}

	client := workerclient.New(baseURL, token, cfg.HTTPClient)
	safePrompt := strings.ReplaceAll(in.Prompt, "'", "'\\''")
	command := fmt.Sprintf("drover-code --headless --prompt '%s'", safePrompt)

	result, err := workerclient.RunContract(ctx, client, workerclient.ContractSpec{
		WorkDir:       in.WorkDir,
		DownloadDir:   in.DownloadDir,
		Command:       command,
		OnStreamLine:  in.OnStreamLine,
		MaxHealthWait: 90 * time.Second,
	})

	if err != nil {
		_ = emitIfPossible(in.OnStreamLine, "status", fmt.Sprintf(`{"event":"ukc_instance_lifecycle","phase":"destroyed","uuid":"%s","ended_at":"%s","reason":"error"}`, inst.UUID, time.Now().UTC().Format(time.RFC3339)))
		return RunOutput{Output: result.Output}, err
	}

	_ = emitIfPossible(in.OnStreamLine, "status", fmt.Sprintf(`{"event":"ukc_instance_lifecycle","phase":"destroyed","uuid":"%s","ended_at":"%s"}`, inst.UUID, time.Now().UTC().Format(time.RFC3339)))
	return RunOutput{Output: result.Output}, nil
}

func managerForRun(in RunInput) (*ukc.Manager, error) {
	token := strings.TrimSpace(in.Token)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("UKC_TOKEN"))
	}
	if token == "" {
		return nil, fmt.Errorf("UKC_TOKEN not configured")
	}
	metro := strings.TrimSpace(in.Metro)
	if metro == "" {
		metro = ukc.MetroFromEnv()
	}
	image := strings.TrimSpace(in.DefaultImage)
	if image == "" {
		image = strings.TrimSpace(os.Getenv("UKC_DEFAULT_AGENT_IMAGE"))
	}
	mgr, err := ukc.NewManagerWithCredentials(token, metro, image)
	if err != nil {
		return nil, err
	}
	return mgr, nil
}

// cleanupInstance performs a best-effort delete with retries. If normal delete
// persistently fails (stubborn UKC instance), it attempts a force StopInstance
// followed by another delete round. This keeps cost control tight and prevents
// orphan billing instances.
func cleanupInstance(ctx context.Context, cfg ukc.Config, uuid string) error {
	const maxAttempts = 3

	// inner helper for delete retries
	tryDelete := func() error {
		var lastErr error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := ukc.DeleteInstance(ctx, cfg, uuid); err == nil {
				return nil
			} else {
				lastErr = err
			}
			select {
			case <-time.After(time.Duration(attempt) * 600 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return lastErr
	}

	if err := tryDelete(); err == nil {
		return nil
	}

	// Normal delete hung or failed — attempt force stop (power off) then delete again.
	// Stop is best-effort; even if it errors we still retry delete (instance may already be gone).
	_ = ukc.StopInstance(ctx, cfg, uuid)

	// brief settle time for stop to take effect on platform
	select {
	case <-time.After(1200 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}

	return tryDelete()
}

// emitIfPossible safely calls the optional OnStreamLine callback.
func emitIfPossible(onStream func(string), eventType, payload string) error {
	if onStream == nil {
		return nil
	}
	// Reuse the same JSON shape the rest of the system uses
	line := fmt.Sprintf(`{"stream":"%s","line":%q}`, eventType, payload)
	onStream(line)
	return nil
}
