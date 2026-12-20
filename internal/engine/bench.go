package engine

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"harness/internal/store"
)

// BenchmarkParams configures `harness bench` multi-team evaluation (§7.2 ARCHITECTURE.md).
type BenchmarkParams struct {
	ContextPaths   []string
	Task           string   // Task / goal text
	TeamIDs        []string // Team configurations to benchmark against one another
	SourceWorkdir  string   // Optional source repository/directory to clone per team
	OutputRoot     string   // Optional parent directory for isolated per-team copies
	ProfileSet     string
	MaxWallTime    string
	MaxTotalTurns  int
	JudgePersonaID string // Optional critic/judge persona ID for comparative verdict
}

// TeamBenchmarkResult captures execution and quota metrics for a single team in a benchmark.
type TeamBenchmarkResult struct {
	TeamID               string          `json:"team_id"`
	RunID                string          `json:"run_id"`
	Workdir              string          `json:"workdir"`
	ArtifactsDir         string          `json:"artifacts_dir"`
	Status               store.RunStatus `json:"status"`
	CompletionStatus     string          `json:"completion_status,omitempty"`
	WallTimeMs           int64           `json:"wall_time_ms"`
	TotalTurns           int             `json:"total_turns"`
	TotalToolCalls       int             `json:"total_tool_calls"`
	TotalTokens          int64           `json:"total_tokens"`
	QuotaUsedDeltaPct    float64         `json:"quota_used_delta_pct"`
	RecommendedArtifacts []string        `json:"recommended_artifacts,omitempty"`
	FinalSummary         string          `json:"final_summary,omitempty"`
	Error                string          `json:"error,omitempty"`
}

// BenchmarkReport aggregates comparative results across all benchmarked teams.
type BenchmarkReport struct {
	Task         string                `json:"task"`
	StartedAt    time.Time             `json:"started_at"`
	CompletedAt  time.Time             `json:"completed_at"`
	Results      []TeamBenchmarkResult `json:"results"`
	JudgeVerdict string                `json:"judge_verdict,omitempty"`
}

// RunBenchmark executes the same task across multiple team configurations in isolated workspace copies.
func (e *Engine) RunBenchmark(ctx context.Context, params BenchmarkParams) (*BenchmarkReport, error) {
	task := strings.TrimSpace(params.Task)
	if task == "" {
		return nil, fmt.Errorf("benchmark task is required")
	}
	if len(params.TeamIDs) == 0 {
		return nil, fmt.Errorf("at least one team ID is required for RunBenchmark")
	}

	outRoot := strings.TrimSpace(params.OutputRoot)
	if outRoot == "" {
		outRoot = filepath.Join(e.store.StateDir(), "benchmarks", store.NewID("bench"))
	}
	if err := os.MkdirAll(outRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create benchmark output root: %w", err)
	}

	report := &BenchmarkReport{
		Task:      task,
		StartedAt: time.Now().UTC(),
		Results:   make([]TeamBenchmarkResult, 0, len(params.TeamIDs)),
	}

	unattended := true
	for idx, rawTeamID := range params.TeamIDs {
		teamID := strings.TrimSpace(rawTeamID)
		if teamID == "" {
			continue
		}

		teamWorkdir, err := prepareBenchmarkWorkdir(ctx, params.SourceWorkdir, outRoot, fmt.Sprintf("bench-%d-%s", idx+1, teamID), filepath.Join(outRoot, fmt.Sprintf("%02d-%s", idx+1, teamID)))
		if err != nil {
			report.Results = append(report.Results, TeamBenchmarkResult{
				TeamID:  teamID,
				Workdir: teamWorkdir,
				Status:  store.RunStatusFailed,
				Error:   err.Error(),
			})
			continue
		}

		start := time.Now()
		runRec, err := e.StartRun(ctx, StartRunParams{
			TeamID:        teamID,
			Goal:          task,
			ContextPaths:  params.ContextPaths,
			Cwd:           teamWorkdir,
			ProfileSet:    params.ProfileSet,
			Unattended:    &unattended,
			MaxWallTime:   params.MaxWallTime,
			MaxTotalTurns: params.MaxTotalTurns,
		})
		if err != nil {
			report.Results = append(report.Results, TeamBenchmarkResult{
				TeamID:  teamID,
				Workdir: teamWorkdir,
				Status:  store.RunStatusFailed,
				Error:   err.Error(),
			})
			continue
		}

		finalRec, wErr := e.WaitForRun(ctx, runRec.ID)
		if wErr != nil {
			_ = e.StopRun(context.Background(), runRec.ID)
			return report, wErr
		}

		wallMs := finalRec.Metrics.WallTimeMs
		if wallMs <= 0 {
			wallMs = time.Since(start).Milliseconds()
		}

		quotaDelta := 0.0
		if finalRec.Metrics.StartQuotaPct != nil && finalRec.Metrics.LastQuotaPct != nil {
			delta := *finalRec.Metrics.StartQuotaPct - *finalRec.Metrics.LastQuotaPct
			if delta > 0 {
				quotaDelta = delta
			}
		}

		report.Results = append(report.Results, TeamBenchmarkResult{
			TeamID:               teamID,
			RunID:                finalRec.ID,
			Workdir:              teamWorkdir,
			ArtifactsDir:         e.store.ArtifactsDir(finalRec.ID),
			Status:               finalRec.Status,
			CompletionStatus:     finalRec.CompletionStatus,
			WallTimeMs:           wallMs,
			TotalTurns:           finalRec.Metrics.TotalTurns,
			TotalToolCalls:       finalRec.Metrics.TotalToolCalls,
			TotalTokens:          finalRec.Metrics.TotalTokens,
			QuotaUsedDeltaPct:    quotaDelta,
			RecommendedArtifacts: finalRec.RecommendedArtifacts,
			FinalSummary:         finalRec.FinalSummary,
		})
	}

	if strings.TrimSpace(params.JudgePersonaID) != "" && len(report.Results) > 0 {
		verdict, err := e.runBenchmarkJudge(ctx, params.JudgePersonaID, params.ProfileSet, outRoot, report, params.ContextPaths)
		if err == nil {
			report.JudgeVerdict = verdict
		}
	}

	report.CompletedAt = time.Now().UTC()
	return report, nil
}

func prepareBenchmarkWorkdir(ctx context.Context, sourceDir, benchRoot, slug, destDir string) (string, error) {
	sourceDir = strings.TrimSpace(sourceDir)
	if sourceDir == "" {
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return destDir, err
		}
		return destDir, nil
	}
	if IsGitRepo(sourceDir) {
		wtPath, _, err := CreateManagedWorktree(ctx, sourceDir, benchRoot, "bench", slug, "")
		if err == nil {
			return wtPath, nil
		}
	}
	if err := copyWorkspaceTree(sourceDir, destDir); err != nil {
		return destDir, err
	}
	return destDir, nil
}

func copyWorkspaceTree(srcRoot, dstRoot string) error {
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(srcRoot, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, srcPath)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dstPath := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		if err := copyFileContents(srcPath, dstPath); err != nil {
			return err
		}
		return os.Chmod(dstPath, info.Mode().Perm())
	})
}

func (e *Engine) runBenchmarkJudge(ctx context.Context, judgePersonaID, profileSet, cwd string, rep *BenchmarkReport, paths []string) (string, error) {
	chat, err := e.CreateChat(ctx, CreateChatParams{
		Title:        "Benchmark Judge",
		ContextPaths: paths,
		Cwd:          cwd,
		ProfileSet:   profileSet,
		PersonaID:    judgePersonaID,
	})
	if err != nil {
		return "", err
	}

	var prompt strings.Builder
	fmt.Fprintf(&prompt, "Compare the following team benchmark results for task:\n%s\n\n", rep.Task)
	for _, r := range rep.Results {
		fmt.Fprintf(&prompt, "## Team: %s (Status: %s, Turns: %d, ToolCalls: %d, WallMs: %d, QuotaDelta: %.2f%%)\nSummary:\n%s\n\n",
			r.TeamID, r.Status, r.TotalTurns, r.TotalToolCalls, r.WallTimeMs, r.QuotaUsedDeltaPct, r.FinalSummary)
	}
	prompt.WriteString("Provide a concise comparative verdict ranking quality vs token/turn efficiency.")

	res, err := e.SendChatMessage(ctx, chat.ID, prompt.String())
	if err != nil {
		return "", err
	}
	return res.Text, nil
}
