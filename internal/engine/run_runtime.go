package engine

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"harness/internal/adapter"
	"harness/internal/config"
	"harness/internal/store"
)

// InitialArtifact describes a pre-populated board artifact created before entry starts (e.g. chat-context.md).
type InitialArtifact struct {
	Name    string
	Summary string
	Content string
}

// StartRunParams configures launching a new Team Run.
type StartRunParams struct {
	TeamID             string
	Goal               string
	SourceChatID       string
	OrchestratedByChat bool `json:"orchestrated_by_chat,omitempty"`

	ContextPaths     []string
	Cwd              string
	ProfileSet       string
	Unattended       *bool
	Autonomy         string
	MemberOverrides  map[string]store.RunMemberOverride
	MaxWallTime      string // Optional CLI override (e.g. --duration 4h)
	MaxTotalTurns    int    // Optional override
	InitialArtifacts []InitialArtifact
}

type queuedMessage struct {
	MessageID    string    `json:"message_id"`
	From         string    `json:"from"`
	To           string    `json:"to"`
	Priority     string    `json:"priority"` // "high" | "normal"
	Summary      string    `json:"summary"`
	ArtifactRefs []string  `json:"artifact_refs,omitempty"`
	IsAutoReturn bool      `json:"is_auto_return,omitempty"`
	QueuedAt     time.Time `json:"queued_at"`
}

type activeTurnObservation struct {
	ctx               context.Context
	cancel            context.CancelFunc
	calledSend        bool
	reported          bool
	calledCompleteRun bool
	calledAskUser     bool
	artifactsWritten  []string
}

type pendingRunCompletion struct {
	agentID              string
	status               string
	summary              string
	recommendedArtifacts []string
}

type agentRuntime struct {
	meta              store.RunTopologyMember
	draining          bool
	turnDone          chan struct{}
	turnCancel        context.CancelFunc
	id                string
	member            config.TeamMember
	resolved          *config.ResolvedMember
	autonomy          adapter.AutonomyMode
	effectiveCwd      string
	worktreeBranch    string
	stagedSkills      []StagedSkill
	readOnlySkillDirs []string
	mcpToken          string
	allowWorktree     bool
	hasHarnessMeta    bool
	status            string
	currentTool       string
	providerSessionID string
	lastBackend       string
	usage             store.AgentUsage
	turnsCompleted    int
	turnsInScope      int
	toolCalls         int
	lastOutput        string
	session           adapter.AgentSession
	inTurn            bool
	lastIdleAt        time.Time
	currentSlot       *turnSlot
	currentObs        *activeTurnObservation
	pendingQuestionCh chan string
	pendingPermReqID  string
}

// runTopology is immutable after construction. Read a snapshot under rt.mu
// alongside member state. Only copies of peer lists may escape to callers.
type runTopology map[string][]string

func (t runTopology) allowedPeers(id string) []string {
	return slices.Clone(t[id])
}

func (t runTopology) canSend(from, to string) bool {
	return from != "" && to != "" && from != to && slices.Contains(t[from], to)
}

type runRuntime struct {
	sourceChatID             string
	orchestratedByChat       bool
	engine                   *Engine
	runID                    string
	team                     *config.Team
	topology                 runTopology
	entryID                  string
	goal                     string
	profileSet               string
	ContextPaths, FocusFiles []string
	baseCwd                  string
	isGitRepo                bool
	unattended               bool
	autonomy                 adapter.AutonomyMode
	stopCondition            config.StopCondition
	budgets                  config.TeamBudgets
	startedAt                time.Time
	priorWallTimeMs          int64

	sem        chan struct{}
	notifyCh   chan struct{}
	doneCh     chan struct{}
	doneOnce   sync.Once
	turnWg     sync.WaitGroup
	cancelLoop context.CancelFunc

	queueMu               sync.Mutex // order durable enqueue and wrap-up discard boundaries
	mu                    sync.Mutex
	status                store.RunStatus
	quotaPauseReason      string
	pendingCompletion     *pendingRunCompletion
	cancelCompletionTimer func()
	wrappingUp            bool
	wrapupPending         bool
	wrapupReason          string
	wrapupTurnsUsed       int
	activeTurns           int
	startingProcs         int
	closingProcs          int
	procChanged           chan struct{}
	gitHeadCheckedAt      map[string]time.Time
	totalTurns            int
	totalToolCalls        int
	roundBaseTurns        int
	roundBaseToolCalls    int
	isFollowUpRound       bool
	peerSendsInRound      int
	lastTurnAgentID       string
	idleNudges            int
	agents                map[string]*agentRuntime
	memberOrder           []string
	inboxes               map[string][]queuedMessage
	pairCounts            map[string]int
	frozenPairs           map[string]bool
	knownGitHeads         map[string]string
	watchedGitDirs        map[string]bool
	msgSeq                atomic.Int64
}

func pairKey(a, b string) string {
	if a < b {
		return a + "|" + b
	}
	return b + "|" + a
}

func computeRunSummaryAutonomy(agents map[string]store.AgentStateSnapshot) string {
	var common string
	for _, snap := range agents {
		if snap.RetiredAt != nil {
			continue
		}
		raw := strings.TrimSpace(snap.Autonomy)
		if raw == "" {
			continue
		}
		norm := string(adapter.NormalizeAutonomyMode(raw))
		if common == "" {
			common = norm
		} else if common != norm {
			return "mixed"
		}
	}
	if common == "" {
		return string(adapter.AutonomyWorkspaceAuto)
	}
	return common
}

func effectiveRunBudgets(team *config.Team, rec *store.RunRecord) config.TeamBudgets {
	budgets := team.Defaults.Budgets
	if rec != nil {
		if strings.TrimSpace(rec.MaxWallTime) != "" {
			budgets.MaxWallTime = strings.TrimSpace(rec.MaxWallTime)
		}
		if rec.MaxTotalTurns > 0 {
			budgets.MaxTotalTurns = rec.MaxTotalTurns
		}
	}
	return budgets
}

func (rt *runRuntime) currentWallTimeMsLocked() int64 {
	elapsed := time.Since(rt.startedAt).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	return rt.priorWallTimeMs + elapsed
}
