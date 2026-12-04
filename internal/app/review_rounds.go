package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/greenhouse"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

type reviewRoundRepository struct {
	name         string
	root         string
	worktree     string
	targetBranch string
	head         string
	workspace    bool
}

type reviewRoundScope struct {
	Binding      store.ReviewRound
	DeltaPatch   []byte
	Cumulative   []byte
	Conflicts    []string
	Guidance     map[string][]byte
	TargetBranch string
}

type generatedReviewRound struct {
	Admission store.ReviewRoundAdmission
	Targets   []store.ReviewTarget
	BriefData []byte
	BriefPath string
	Files     map[string][]byte
}

type reviewRoundJSON struct {
	Round            int                    `json:"round"`
	MaxRounds        int                    `json:"max_rounds"`
	RemainingRounds  int                    `json:"remaining_rounds"`
	LeadInstructions []string               `json:"lead_instructions"`
	Repositories     []reviewRoundJSONEntry `json:"repositories"`
}

type reviewRoundJSONEntry struct {
	Repository      string   `json:"repository"`
	TargetBranch    string   `json:"target_branch"`
	ScopeKind       string   `json:"scope_kind"`
	ScopeBaseSHA    string   `json:"scope_base_sha"`
	HeadSHA         string   `json:"head_sha"`
	TargetCommitSHA string   `json:"target_commit_sha"`
	BaselineTree    string   `json:"baseline_tree"`
	DeltaSHA256     string   `json:"delta_sha256"`
	ConflictedPaths []string `json:"conflicted_paths"`
}

func (s *Service) reviewStart(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("review start", args, map[string]flagSpec{"name": {}, "profile": {}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 1 {
		return axi.Usage("review start requires one Task id")
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if err := s.requireLead(ctx.Context, db, project); err != nil {
		return err
	}
	change, err := s.currentTask(ctx.Context, db, project, parsed.Positionals[0])
	if err != nil {
		return err
	}
	if change.Type == "research" {
		return s.startReportReview(ctx, home, project, change, parsed.Flags["profile"], parsed.Flags["name"])
	}
	return s.startReviewRound(ctx, db, home, project, change, parsed.Flags["profile"], parsed.Flags["name"], true)
}

func (s *Service) startReviewRound(ctx *axi.Context, db *store.DB, home string, project store.Project, change store.Task, profile, name string, explicitStart bool) error {
	if project.IsDirectory() {
		return axi.Failure("review_round_unsupported", "directory Tasks cannot be reviewed as Git rounds", false)
	}
	if change.Type != "change" {
		return axi.Failure("review_round_target_invalid", "Review Rounds require a Change Task", false)
	}
	plan, err := change.AdmittedPlan()
	if err != nil {
		return admittedPlanFailure(err)
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return err
	}
	sandbox, sandboxErr := db.SandboxByTask(ctx.Context, change.ID)
	if sandboxErr != nil && !store.IsNotFound(sandboxErr) {
		return sandboxErr
	}
	if sandboxErr != nil || sandbox.State != "held" || sandbox.TaskID != change.ID || filepath.Clean(sandbox.Path) != filepath.Clean(change.WorktreePath) {
		return axi.Failure("review_sandbox_missing", "Change Task does not hold its recorded Sandbox, so Review cannot use its checkout", false, "Relaunch the Change Task to reacquire its Sandbox, then retry `posse review start`")
	}
	if taskUsesGreenhouseReviewProvider(change, cfg, "") {
		var targets []store.ReviewTarget
		if project.IsWorkspace() {
			heads, err := greenhouseWorkspacePendingHeads(ctx.Context, db, project, change)
			if err != nil {
				return err
			}
			for _, member := range heads {
				targets = append(targets, store.ReviewTarget{Repository: member.Repository, Commit: member.Head})
			}
		} else {
			head, err := lockedTaskBranchAuthorHead(ctx.Context, db, project.Root, change.Branch)
			if err != nil {
				return err
			}
			targets = []store.ReviewTarget{{Repository: project.Name, Commit: head}}
		}
		if len(targets) > 0 {
			allPassed := true
			for _, target := range targets {
				passed, err := db.GreenhouseGatePass(ctx.Context, change.ID, target.Repository, target.Commit, greenhouseBlockAt(change))
				if err != nil {
					return err
				}
				if !passed {
					allPassed = false
					break
				}
			}
			if allPassed {
				return ctx.Print(axi.Object{{Key: "task", Value: taskIDString(change.Seq)}, {Key: "review", Value: "Greenhouse Verdict reused"}})
			}
			findings, err := db.ProviderFindingsForTask(ctx.Context, change.ID)
			if err != nil {
				return err
			}
			for _, target := range targets {
				for _, finding := range findings {
					if finding.Repository == target.Repository && finding.HeadSHA == target.Commit && finding.State == "disputed" {
						disputePath := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(change.Seq), "greenhouse", "disputes", finding.Repository+"-"+target.Commit+".md")
						return axi.Failure("greenhouse_dispute_pending", "Greenhouse finding "+finding.PatternKey+" remains unresolved at this exact head; `posse review start` did not create a new run", false, "Record the Worker's evidence at `"+disputePath+"` and resolve the finding before requesting another Verdict")
					}
				}
			}
			if plan != nil && plan.ValidationLoops != nil && plan.ValidationLoops.Review.Enabled {
				usage, err := db.ReviewCapUsage(ctx.Context, change.ID)
				if err != nil {
					return err
				}
				used, max := reviewCapUsed(change, usage), plan.ValidationLoops.MaxReviewRounds()
				if used >= max {
					if _, err := db.ReviewCapGrant(ctx.Context, change.ID); store.IsNotFound(err) {
						return s.reviewCapFailure(ctx.Context, db, project, change, used, max)
					} else if err != nil {
						return err
					}
				}
			}
		}
		requestsBefore, err := db.GreenhouseReviewRequests(ctx.Context, project.ID)
		if err != nil {
			return err
		}
		priorRequestOutcomes := make(map[int64]string, len(requestsBefore))
		for _, request := range requestsBefore {
			priorRequestOutcomes[request.ID] = request.Outcome
		}
		started := false
		if err := s.startParallelGreenhouseReviewsTracked(ctx.Context, db, home, project, change, targets, &started, explicitStart); err != nil {
			return err
		}
		requests, err := db.GreenhouseReviewRequests(ctx.Context, project.ID)
		if err != nil {
			return err
		}
		roundDir := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(change.Seq), "greenhouse")
		for _, target := range targets {
			for _, request := range requests {
				if request.TaskID == change.ID && request.Repository == target.Repository && request.RequestedHead == target.Commit && request.Outcome == "verdict" && priorRequestOutcomes[request.ID] != "verdict" {
					started = true
					break
				}
			}
			if started {
				break
			}
			pending := filepath.Join(roundDir, target.Repository+".pending.json")
			if _, err := os.Stat(pending); err == nil {
				started = true
				break
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			owner, err := readParallelReviewOwner(parallelReviewOwnerPath(roundDir, target.Repository))
			if err != nil {
				return err
			}
			if owner != nil && owner.PID != os.Getpid() && owner.Head == target.Commit {
				process, err := os.FindProcess(owner.PID)
				if err != nil {
					return err
				}
				if process.Signal(syscall.Signal(0)) == nil {
					started = true
					break
				}
			}
		}
		if !started {
			return axi.Failure("greenhouse_review_not_started", "No Greenhouse run was created for the requested head", false, "Inspect the Greenhouse request and owner state, then retry `posse review start`")
		}
		return ctx.Print(axi.Object{{Key: "task", Value: taskIDString(change.Seq)}, {Key: "review", Value: "Greenhouse Verdict requested"}})
	}
	candidateReview := plan != nil && (plan.Review == "full-pipeline" || workspaceHasFullPipeline(plan))
	if candidateReview {
		pendingRefresh, err := db.OutstandingValidationFixHead(ctx.Context, change.ID, "freshness")
		if err != nil {
			return err
		}
		if pendingRefresh != "" {
			return ctx.Print(axi.Object{{Key: "task", Value: taskIDString(change.Seq)}, {Key: "state", Value: "refresh_queued"}, {Key: "help", Value: []any{"The target-refresh instruction is already in flight; wait for the Worker's next done Signal before starting Review"}}})
		}
		if change.State != store.StateWorking && change.State != store.StateStalled && change.State != store.StateDone && change.State != store.StateMerging {
			return axi.Failure("review_target_incomplete", "Change Task must be active before its private candidate can be reviewed", false, "Answer the Worker with `posse send "+taskIDString(change.Seq)+"`; a full-pipeline Worker requests Review with `posse signal done` after submitting its private candidates")
		}
		if err := s.prepareReviewCandidateCheckouts(ctx.Context, db, home, project, change, plan); err != nil {
			var failure *axi.Error
			if errors.As(err, &failure) && failure.Code == "candidate_target_moved" {
				return s.queueReviewTargetRefresh(ctx, db, project, change)
			}
			return err
		}
	} else if err := reviewableChange(change); err != nil {
		return err
	}
	plan, err = change.AdmittedPlan()
	if err != nil {
		return admittedPlanFailure(err)
	}
	if plan == nil || plan.ValidationLoops == nil || !plan.ValidationLoops.Review.Enabled {
		return axi.Failure("review_loop_disabled", "Change Task "+taskIDString(change.Seq)+" has no enabled, frozen Review Loop", false)
	}
	maxRounds := plan.ValidationLoops.MaxReviewRounds()
	if maxRounds < 1 || maxRounds > 3 {
		return axi.Failure("plan_invalid", "Change Task has an invalid frozen Review Round cap", false)
	}
	if plan.ValidationLoops.ReviewParallel == "greenhouse" {
		targets, err := changeCandidateTargets(ctx.Context, db, project, change)
		if err != nil {
			return err
		}
		if err := s.startParallelGreenhouseReviewsTracked(ctx.Context, db, home, project, change, targets, nil, explicitStart); err != nil {
			return err
		}
	}
	if profile == "" {
		profile, err = s.autoStartReviewProfile(ctx.Context, project, home)
		if err != nil {
			return err
		}
	}
	generated, err := buildReviewRound(ctx.Context, db, project, change, *plan, maxRounds, home)
	if err != nil {
		return err
	}
	if name == "" {
		name = fmt.Sprintf("review-round-%d", generated.Admission.Round)
	}
	if err := validateWorkerName(name); err != nil {
		return invalidWorkerNameFailure(name, err)
	}
	args := []string{"--name", name}
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	err = s.spawnTask(ctx, args, generated)
	var failure *axi.Error
	if errors.As(err, &failure) && failure.Code == "review_round_cap" {
		usage, usageErr := db.ReviewCapUsage(ctx.Context, change.ID)
		if usageErr != nil {
			return usageErr
		}
		used := reviewCapUsed(change, usage)
		binding, headErr := reviewCapHead(ctx.Context, db, project, change)
		if headErr != nil {
			return headErr
		}
		if noticeErr := s.raiseReviewCapNotice(ctx.Context, db, project, change, binding, used, maxRounds); noticeErr != nil {
			return noticeErr
		}
		return axi.Failure("review_round_cap", fmt.Sprintf("frozen Review and repair cap reached at %s (%d of %d rounds used)", binding.label(), used, maxRounds), false, "Wait for the User's `review_cap` Decision")
	}
	return err
}

func (s *Service) queueReviewTargetRefresh(ctx *axi.Context, db *store.DB, project store.Project, change store.Task) error {
	lanes, err := changedCandidateLanes(ctx.Context, db, project, change)
	if err != nil {
		return err
	}
	queued := false
	candidateTargetPinMoved := false
	for _, lane := range lanes {
		candidate, err := db.LatestValidationCandidate(ctx.Context, change.ID, lane.repo)
		if err != nil {
			return err
		}
		targetHead, err := lane.targetHead(ctx.Context)
		if err != nil {
			return err
		}
		if targetHead == "" {
			return axi.Failure("candidate_target_missing", lane.memberLabel("the frozen target branch is missing"), false)
		}
		freshness := prTargetFreshness{Branch: lane.targetBranch(), Tip: targetHead, Local: lane.localDelivery(), Root: lane.task.WorktreePath}
		checked, err := freshness.of(ctx.Context, freshness.Root, candidate.CandidateSHA)
		if err != nil {
			return err
		}
		if checked.Fresh {
			candidateTargetPinMoved = candidateTargetPinMoved || candidate.TargetSHA != targetHead
			continue
		}
		instructionQueued, err := queueTargetMergeInstruction(ctx.Context, db, change, lane.repo, freshness, candidate.CandidateSHA)
		if err != nil {
			return err
		}
		if !instructionQueued {
			candidateTargetPinMoved = candidateTargetPinMoved || candidate.TargetSHA != targetHead
			continue
		}
		queued = true
	}
	if !queued {
		if candidateTargetPinMoved {
			return axi.Failure("candidate_target_moved", "the current target is already in the candidate head, but differs from the candidate's recorded target", false, "From the Task Sandbox, run `posse publish --refresh \"<summary>\"` to submit a candidate pinned to the current target, then rerun Review and validation")
		}
		return axi.Failure("candidate_target_moved", "candidate target changed before Review admission but no stale candidate lane remains", true)
	}
	if err := s.deliverNotices(ctx.Context, db, project); err != nil && !isHerdrUnavailable(err) {
		return err
	}
	return ctx.Print(axi.Object{{Key: "task", Value: taskIDString(change.Seq)}, {Key: "state", Value: "refresh_queued"}, {Key: "help", Value: []any{"Posse queued the target-refresh instruction; wait for the Worker's next done Signal before starting Review"}}})
}

func reviewScopeInstructions(ctx context.Context, db *store.DB, taskID int64) ([]string, error) {
	signals, err := db.TaskSignals(ctx, taskID, 1000)
	if err != nil {
		return nil, err
	}
	var completionAt int64
	foundCompletion := false
	for _, signal := range signals {
		if signal.Verb == "done" {
			completionAt = signal.At
			foundCompletion = true
			break
		}
	}
	if !foundCompletion {
		return nil, nil
	}
	messages, err := db.DeliveredTaskMessagesThrough(ctx, taskID, completionAt)
	if err != nil {
		return nil, err
	}
	instructions := make([]string, 0, len(messages))
	for _, message := range messages {
		instructions = append(instructions, message.Body)
	}
	return instructions, nil
}

func workspaceHasFullPipeline(plan *taskplan.Plan) bool {
	if plan == nil {
		return false
	}
	for _, member := range plan.Execution.Members {
		if member.Review == "full-pipeline" {
			return true
		}
	}
	return false
}

func (s *Service) prepareReviewCandidateCheckouts(ctx context.Context, db *store.DB, home string, project store.Project, change store.Task, plan *taskplan.Plan) error {
	if plan == nil {
		return nil
	}
	lanes, err := changedCandidateLanes(ctx, db, project, change)
	if err != nil {
		return err
	}
	for _, lane := range lanes {
		candidate, err := db.LatestValidationCandidate(ctx, change.ID, lane.repo)
		if err != nil || candidate.State != store.ValidationCandidateActive && candidate.State != store.ValidationCandidatePromoted {
			return axi.Failure("candidate_missing", lane.memberLabel("full-pipeline review requires a submitted private candidate"), false)
		}
		if candidate.State == store.ValidationCandidateActive {
			if err := s.ensureCandidateCheckout(ctx, db, home, lane.task, candidate); err != nil {
				return err
			}
		}
		targetHead, err := lane.targetHead(ctx)
		if err != nil {
			return err
		}
		if targetHead == "" || targetHead != candidate.TargetSHA {
			if candidate.State == store.ValidationCandidateActive && targetHead != "" {
				if err := db.MarkValidationCandidateStale(ctx, candidate.ID, targetHead); err != nil {
					return err
				}
			} else if targetHead != "" {
				if err := db.InvalidateValidationStages(ctx, candidate.ID, targetHead); err != nil {
					return err
				}
			}
			return axi.Failure("candidate_target_moved", lane.memberLabel("frozen target changed before Review admission"), false, "Submit a fresh candidate and rerun validation")
		}
	}
	return nil
}

func buildReviewRound(ctx context.Context, db *store.DB, project store.Project, change store.Task, plan taskplan.Plan, maxRounds int, home string) (*generatedReviewRound, error) {
	targets, err := changeCandidateTargets(ctx, db, project, change)
	if err != nil {
		return nil, axi.Failure("review_target_unresolved", "cannot pin the reviewed Change revision: "+err.Error(), false)
	}
	priorRounds, err := db.ReviewRoundsFor(ctx, change.ID)
	if err != nil {
		return nil, err
	}
	used := map[int]bool{}
	previous := map[string]store.ReviewRound{}
	for _, round := range priorRounds {
		if round.Status != "verdict" {
			continue
		}
		used[round.Round] = true
		current, found := previous[round.Repository]
		if !found || round.Round > current.Round {
			previous[round.Repository] = round
		}
	}
	roundNumber := len(used) + 1
	leadInstructions, err := reviewScopeInstructions(ctx, db, change.ID)
	if err != nil {
		return nil, err
	}
	repositories, err := reviewRoundRepositories(ctx, db, project, change, targets)
	if err != nil {
		return nil, err
	}
	var scopes []reviewRoundScope
	for _, repository := range repositories {
		scope, err := calculateReviewRoundScope(ctx, repository, previous[repository.name], roundNumber, plan.ValidationLoops.Review.Guidance)
		if err != nil {
			return nil, err
		}
		scope.Binding.ChangeTaskID = change.ID
		scopes = append(scopes, scope)
	}
	if len(scopes) == 0 {
		return nil, axi.Failure("review_target_unresolved", "Change Task has no changed repository to review", false)
	}
	return renderReviewRound(ctx, db, change, plan, maxRounds, roundNumber, targets, scopes, leadInstructions, filepath.Join(home, "projects", project.Name, "tasks"), project.IsWorkspace())
}

func reviewRoundRepositories(ctx context.Context, db *store.DB, project store.Project, change store.Task, targets []store.ReviewTarget) ([]reviewRoundRepository, error) {
	if !project.IsWorkspace() {
		if len(targets) != 1 || targets[0].Repository != project.Name {
			return nil, axi.Failure("review_target_unresolved", "Change candidate does not match its Project repository", false)
		}
		worktree := change.WorktreePath
		if isFullPipelineTask(change, "") {
			candidate, err := db.LatestValidationCandidate(ctx, change.ID, "")
			if err != nil || candidate.CandidateSHA != targets[0].Commit || candidate.State != store.ValidationCandidateActive && candidate.State != store.ValidationCandidatePromoted {
				return nil, axi.Failure("candidate_missing", "private candidate changed before Review admission", false)
			}
			worktree = candidate.WorktreePath
		}
		return []reviewRoundRepository{{name: project.Name, root: project.Root, worktree: worktree, targetBranch: taskTargetBranch(project, change), head: targets[0].Commit}}, nil
	}
	projectRepos, err := db.ProjectRepos(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]store.ProjectRepo, len(projectRepos))
	for _, repo := range projectRepos {
		byName[repo.Name] = repo
	}
	taskRepos, err := db.TaskRepos(ctx, change.ID)
	if err != nil {
		return nil, err
	}
	targetByName := make(map[string]string, len(targets))
	for _, target := range targets {
		targetByName[target.Repository] = target.Commit
	}
	var repositories []reviewRoundRepository
	for _, taskRepo := range taskRepos {
		if taskRepo.State == store.TaskRepoUnchanged {
			continue
		}
		repo, found := byName[taskRepo.Repo]
		head := targetByName[taskRepo.Repo]
		if !found || head == "" {
			return nil, axi.Failure("review_target_unresolved", "cannot resolve changed workspace Member "+taskRepo.Repo, false)
		}
		targetBranch := taskRepo.TargetBranch
		if targetBranch == "" {
			targetBranch = repo.DefaultBranch
		}
		worktree := taskRepo.WorktreePath
		if isFullPipelineTask(change, taskRepo.Repo) {
			candidate, err := db.LatestValidationCandidate(ctx, change.ID, taskRepo.Repo)
			if err != nil || candidate.CandidateSHA != head || candidate.State != store.ValidationCandidateActive && candidate.State != store.ValidationCandidatePromoted {
				return nil, axi.Failure("candidate_missing", "private candidate changed before Review admission for Member "+taskRepo.Repo, false)
			}
			worktree = candidate.WorktreePath
		}
		repositories = append(repositories, reviewRoundRepository{name: taskRepo.Repo, root: filepath.Join(project.Root, repo.Path), worktree: worktree, targetBranch: targetBranch, head: head, workspace: true})
	}
	sort.Slice(repositories, func(i, j int) bool { return repositories[i].name < repositories[j].name })
	return repositories, nil
}

func calculateReviewRoundScope(ctx context.Context, repository reviewRoundRepository, previous store.ReviewRound, round int, guidance []string) (reviewRoundScope, error) {
	if repository.root == "" || repository.worktree == "" || repository.targetBranch == "" || repository.head == "" {
		return reviewRoundScope{}, fmt.Errorf("incomplete review scope for repository %s", repository.name)
	}
	targetRef := "refs/heads/" + repository.targetBranch
	if _, err := gitOutput(ctx, repository.root, "remote", "get-url", "origin"); err == nil {
		targetRef = "refs/remotes/origin/" + repository.targetBranch
		if _, err := gitFetch(ctx, repository.root, "origin", repository.targetBranch+":"+targetRef); err != nil {
			return reviewRoundScope{}, axi.Failure("review_target_unavailable", "could not fetch frozen target origin/"+repository.targetBranch+" for "+repository.name, true, err.Error())
		}
	} else if _, err := gitOutput(ctx, repository.root, "rev-parse", "--verify", targetRef+"^{commit}"); err != nil {
		return reviewRoundScope{}, axi.Failure("review_target_unavailable", "frozen target branch "+repository.targetBranch+" is unavailable for "+repository.name, false, err.Error())
	}
	targetTip, err := gitOutput(ctx, repository.root, "rev-parse", "--verify", targetRef+"^{commit}")
	if err != nil {
		return reviewRoundScope{}, axi.Failure("review_target_unavailable", "cannot resolve the frozen target for "+repository.name, false, err.Error())
	}
	targetCommit, err := gitOutput(ctx, repository.root, "merge-base", repository.head, targetTip)
	if err != nil {
		return reviewRoundScope{}, axi.Failure("review_target_unavailable", "cannot find the frozen target base for "+repository.name, false, err.Error())
	}
	baselineCommit := targetCommit
	scopeBase := targetCommit
	scopeKind := "full"
	baselineTree, err := gitOutput(ctx, repository.root, "rev-parse", "--verify", baselineCommit+"^{tree}")
	if err != nil {
		return reviewRoundScope{}, err
	}
	var conflicts []string
	if previous.Round > 0 {
		scopeBase = previous.HeadSHA
		_, ancestorErr := gitOutput(ctx, repository.root, "merge-base", "--is-ancestor", previous.HeadSHA, repository.head)
		if ancestorErr != nil {
			scopeKind = "full_fallback"
		} else {
			scopeKind = "delta"
			_, containsErr := gitOutput(ctx, repository.root, "merge-base", "--is-ancestor", targetCommit, previous.HeadSHA)
			if containsErr == nil {
				baselineCommit = previous.HeadSHA
				baselineTree, err = gitOutput(ctx, repository.root, "rev-parse", "--verify", baselineCommit+"^{tree}")
			} else {
				baselineTree, conflicts, err = virtualMergeTree(ctx, repository.root, previous.HeadSHA, targetCommit)
			}
			if err != nil {
				return reviewRoundScope{}, err
			}
		}
	}
	if scopeKind == "full_fallback" {
		baselineCommit = targetCommit
		scopeBase = targetCommit
		baselineTree, err = gitOutput(ctx, repository.root, "rev-parse", "--verify", baselineCommit+"^{tree}")
		if err != nil {
			return reviewRoundScope{}, err
		}
	}
	conflictedPaths, err := json.Marshal(conflicts)
	if err != nil {
		return reviewRoundScope{}, err
	}
	delta, err := gitOutputRaw(ctx, repository.root, reviewDeltaArgs(repository.workspace, repository.name, baselineTree, repository.head, conflicts)...)
	if err != nil {
		return reviewRoundScope{}, err
	}
	cumulativeArgs := append(reviewDiffArgs(repository.workspace, repository.name), targetCommit, repository.head)
	cumulative, err := gitOutputRaw(ctx, repository.root, cumulativeArgs...)
	if err != nil {
		return reviewRoundScope{}, err
	}
	digest := sha256.Sum256([]byte(delta))
	guidanceFiles, err := readReviewGuidance(ctx, repository.root, targetTip, repository.targetBranch, guidance)
	if err != nil {
		return reviewRoundScope{}, err
	}
	return reviewRoundScope{
		Binding: store.ReviewRound{
			Round: round, Repository: repository.name, ScopeKind: scopeKind, ScopeBaseSHA: scopeBase,
			HeadSHA: repository.head, TargetCommitSHA: targetCommit, BaselineTree: baselineTree,
			DeltaSHA256: hex.EncodeToString(digest[:]), ConflictedPaths: string(conflictedPaths), Status: "admitted",
		},
		DeltaPatch: []byte(delta), Cumulative: []byte(cumulative), Conflicts: conflicts,
		Guidance: guidanceFiles, TargetBranch: repository.targetBranch,
	}, nil
}

func reviewDiffArgs(workspace bool, repository string) []string {
	args := []string{"diff", "--binary", "--no-ext-diff"}
	if workspace {
		prefix := repository + "/"
		args = append(args, "--src-prefix=a/"+prefix, "--dst-prefix=b/"+prefix)
	}
	return args
}

// A conflicted path's virtual baseline holds conflict markers and target-side
// lines, so delta.patch leaves it out and the Reviewer reads it in cumulative.patch.
func reviewDeltaArgs(workspace bool, repository, baselineTree, head string, conflicts []string) []string {
	args := append(reviewDiffArgs(workspace, repository), baselineTree, head)
	if len(conflicts) > 0 {
		args = append(args, "--", ":(top)")
		for _, conflict := range conflicts {
			args = append(args, ":(top,exclude,literal)"+conflict)
		}
	}
	return args
}

func virtualMergeTree(ctx context.Context, root, reviewed, target string) (string, []string, error) {
	output, err := commandStdoutArgs(ctx, "", "git", "-C", root, "merge-tree", "--write-tree", "--name-only", "-z", reviewed, target)
	trimmed := strings.TrimLeft(output, "\n\r\t ")
	separator := strings.IndexAny(trimmed, "\n\x00")
	if separator < 0 {
		return "", nil, fmt.Errorf("git merge-tree did not return a virtual baseline tree: %w", err)
	}
	tree := strings.TrimSpace(trimmed[:separator])
	if len(tree) != 40 && len(tree) != 64 {
		return "", nil, fmt.Errorf("git merge-tree returned invalid tree id %q", tree)
	}
	if _, verifyErr := gitOutput(ctx, root, "cat-file", "-e", tree+"^{tree}"); verifyErr != nil {
		return "", nil, fmt.Errorf("git merge-tree returned an unavailable tree %s: %w", tree, verifyErr)
	}
	rest := trimmed[separator+1:]
	pathsEnd := strings.Index(rest, "\x00\x00")
	if pathsEnd < 0 {
		pathsEnd = strings.Index(rest, "\n\n")
	}
	var paths []string
	if pathsEnd >= 0 {
		pathSection := rest[:pathsEnd]
		if strings.Contains(pathSection, "\x00") {
			paths = strings.Split(pathSection, "\x00")
		} else if pathSection != "" {
			paths = strings.Split(pathSection, "\n")
		}
	}
	conflictSet := make(map[string]bool, len(paths))
	for _, candidate := range paths {
		candidate = strings.Trim(candidate, "\r\n")
		if candidate != "" {
			conflictSet[candidate] = true
		}
	}
	conflicts := make([]string, 0, len(conflictSet))
	for candidate := range conflictSet {
		conflicts = append(conflicts, candidate)
	}
	sort.Strings(conflicts)
	if err != nil && len(conflicts) == 0 {
		// A conflict can have no path output for unusual merge drivers, but a
		// completed virtual tree is still a valid baseline. Other failures do
		// not return a tree object and were rejected above.
		if strings.Contains(strings.ToLower(err.Error()), "exit status 1") {
			return tree, conflicts, nil
		}
	}
	return tree, conflicts, nil
}

const reviewDirPlaceholder = "{{review_dir}}"

// The Review Task's sequence is unknown until admission, so the generated
// brief names its files through a placeholder resolved once the Task home exists.
func withReviewDir(text, taskHome string) string {
	return strings.ReplaceAll(text, reviewDirPlaceholder, filepath.Join(taskHome, "review"))
}

func readReviewGuidance(ctx context.Context, root, targetRef, targetBranch string, paths []string) (map[string][]byte, error) {
	files := make(map[string][]byte, len(paths))
	for _, name := range paths {
		clean := path.Clean(strings.ReplaceAll(name, "\\", "/"))
		if clean == "." || strings.HasPrefix(clean, "../") || clean == ".." || strings.HasPrefix(clean, "/") || strings.Contains(name, "\\") {
			return nil, axi.Failure("review_guidance_invalid", fmt.Sprintf("guidance path %q is not a safe repository-relative path", name), false)
		}
		data, err := commandStdoutArgs(ctx, "", "git", "-C", root, "show", targetRef+":"+clean)
		if err != nil {
			return nil, axi.Failure("review_guidance_unavailable", "cannot read guidance path "+clean+" from origin/"+targetBranch, false, err.Error())
		}
		files[clean] = []byte(data)
	}
	return files, nil
}

func renderReviewRound(ctx context.Context, db *store.DB, change store.Task, plan taskplan.Plan, maxRounds, round int, targets []store.ReviewTarget, scopes []reviewRoundScope, leadInstructions []string, projectTasksPath string, workspace bool) (*generatedReviewRound, error) {
	files := map[string][]byte{}
	var roundEntries []reviewRoundJSONEntry
	var delta, cumulative, conflictText strings.Builder
	guidanceRoot := "review/guidance"
	for _, scope := range scopes {
		binding := scope.Binding
		paths := scope.Conflicts
		delta.Write(scope.DeltaPatch)
		cumulative.Write(scope.Cumulative)
		for _, conflict := range paths {
			fmt.Fprintf(&conflictText, "%s:%s\n", binding.Repository, conflict)
		}
		for name, contents := range scope.Guidance {
			relative := name
			if workspace {
				relative = filepath.Join(binding.Repository, filepath.FromSlash(name))
			}
			files[filepath.ToSlash(filepath.Join(guidanceRoot, relative))] = contents
		}
		roundEntries = append(roundEntries, reviewRoundJSONEntry{
			Repository: binding.Repository, TargetBranch: scope.TargetBranch, ScopeKind: binding.ScopeKind,
			ScopeBaseSHA: binding.ScopeBaseSHA, HeadSHA: binding.HeadSHA, TargetCommitSHA: binding.TargetCommitSHA,
			BaselineTree: binding.BaselineTree, DeltaSHA256: binding.DeltaSHA256, ConflictedPaths: paths,
		})
	}
	ledger, err := reviewLedgerMarkdown(ctx, db, change.ID)
	if err != nil {
		return nil, err
	}
	remainingRounds := maxRounds - round
	if remainingRounds < 0 {
		remainingRounds = 0
	}
	roundContents, err := json.MarshalIndent(reviewRoundJSON{Round: round, MaxRounds: maxRounds, RemainingRounds: remainingRounds, LeadInstructions: leadInstructions, Repositories: roundEntries}, "", "  ")
	if err != nil {
		return nil, err
	}
	files["review/round.json"] = append(roundContents, '\n')
	files["review/delta.patch"] = []byte(delta.String())
	files["review/cumulative.patch"] = []byte(cumulative.String())
	files["review/conflicts.txt"] = []byte(conflictText.String())
	files["review/ledger.md"] = []byte(ledger)
	briefData := generatedReviewBrief(change, plan, round, scopes, leadInstructions, workspace)
	briefPath := filepath.Join(projectTasksPath, "review-rounds", fmt.Sprintf("t%d-round-%d.md", change.Seq, round))
	bindings := store.ReviewRoundAdmission{
		ChangeTaskID: change.ID, Round: round, MaxRounds: maxRounds,
		SharedRepairBudget: planUsesSharedReviewRepairCap(&plan),
	}
	for _, scope := range scopes {
		bindings.Bindings = append(bindings.Bindings, scope.Binding)
	}
	return &generatedReviewRound{Admission: bindings, Targets: targets, BriefData: briefData, BriefPath: briefPath, Files: files}, nil
}

func reviewLedgerMarkdown(ctx context.Context, db *store.DB, changeTaskID int64) (string, error) {
	entries, err := db.ReviewLedgerFor(ctx, changeTaskID)
	if err != nil {
		return "", err
	}
	var builder strings.Builder
	builder.WriteString("# Finding Ledger\n")
	if len(entries) == 0 {
		builder.WriteString("\nNo findings have been recorded yet.\n")
	} else {
		builder.WriteString("\n| Finding | Pattern | State | Severity | Fingerprint |\n| --- | --- | --- | --- | --- |\n")
		for _, entry := range entries {
			fmt.Fprintf(&builder, "| F-%d | P-%d `%s` | %s | %s | `%s` |\n", entry.FindingSeq, entry.PatternSeq, entry.PatternKey, entry.State, entry.Severity, entry.Fingerprint)
		}
	}
	builder.WriteString("\n## Patterns claimed fixed since the previous verdict\n")
	claimed := false
	for _, entry := range entries {
		if entry.State == "fix_claimed" {
			fmt.Fprintf(&builder, "- P-%d `%s` (F-%d)\n", entry.PatternSeq, entry.PatternKey, entry.FindingSeq)
			claimed = true
		}
	}
	if !claimed {
		builder.WriteString("\nNone.\n")
	}
	return builder.String(), nil
}

func refreshAdmittedReviewLedgers(ctx context.Context, db *store.DB, home string, project store.Project, change store.Task) error {
	rounds, err := db.ReviewRoundsFor(ctx, change.ID)
	if err != nil {
		return err
	}
	ledger, err := reviewLedgerMarkdown(ctx, db, change.ID)
	if err != nil {
		return err
	}
	refreshed := map[int64]bool{}
	for _, round := range rounds {
		if round.Status != "admitted" || refreshed[round.ReviewTaskID] {
			continue
		}
		refreshed[round.ReviewTaskID] = true
		reviewTask, err := db.TaskByID(ctx, project.ID, round.ReviewTaskID)
		if err != nil {
			return err
		}
		taskHome := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(reviewTask.Seq))
		if err := writeReviewRoundFiles(taskHome, map[string][]byte{"review/ledger.md": []byte(ledger)}); err != nil {
			return err
		}
	}
	return nil
}

func generatedReviewBrief(change store.Task, plan taskplan.Plan, round int, scopes []reviewRoundScope, leadInstructions []string, workspace bool) []byte {
	var builder strings.Builder
	fmt.Fprintf(&builder, "---\ntype: review\ntitle: Review round %d of t%d\ndone_when: the round records an anchored review verdict\nreview_of: t%d\n", round, change.Seq, change.Seq)
	if workspace {
		var names []string
		for _, scope := range scopes {
			names = append(names, scope.Binding.Repository)
		}
		sort.Strings(names)
		fmt.Fprintf(&builder, "repos: [%s]\n", strings.Join(names, ", "))
	}
	builder.WriteString("---\n")
	fmt.Fprintf(&builder, "Review this candidate as a numbered Review Round.\n\n## Review Round %d\n\nReview only findings in `{{review_dir}}/delta.patch`, using `{{review_dir}}/cumulative.patch` for context. An introduced finding at blocking severity on a line `{{review_dir}}/cumulative.patch` adds also counts. The immutable bindings are in `{{review_dir}}/round.json`; conflicts are listed in `{{review_dir}}/conflicts.txt`; the Finding Ledger is in `{{review_dir}}/ledger.md`. Repository guidance is copied into `{{review_dir}}/guidance/` from the frozen target's origin ref, never from the Change branch. Do not modify the checkout.\n\nFinish by writing a JSON file in this Task's scratch directory using this schema, then signal done with `--report <report-file> --verdict <pass|changes_requested|inconclusive> --findings <findings-file>`. A pass must have no blocking open findings; Posse derives and checks the verdict. Use an empty patterns array for no findings.\n\n```json\n{\n  \"schema\": \"posse.review-findings.v1\",\n  \"patterns\": [{\n    \"key\": \"unchecked-error-return\",\n    \"title\": \"Store write errors are dropped\",\n    \"rule\": \"Every store write error reaches the caller\",\n    \"root_cause\": \"New helpers ignore database errors\",\n    \"fix_guidance\": \"Check every new write call in the affected package\",\n    \"severity\": \"P1\",\n    \"origin\": \"introduced\",\n    \"instances\": [{\n      \"repository\": \"posse\", \"path\": \"internal/app/x.go\", \"line\": 42,\n      \"symbol\": \"saveRound\", \"excerpt\": \"db.Exec(ctx, q)\",\n      \"description\": \"The returned error is ignored\", \"cause\": null,\n      \"matches\": null, \"regresses\": null\n    }]\n  }],\n  \"resolutions\": [{\n    \"finding\": \"F-3\", \"status\": \"resolved\",\n    \"note\": \"The error is now returned at x.go:42\"\n  }]\n}\n```\n\nEach excerpt must occur in its repository file at the bound head after whitespace normalization. Use `cause: \"path:line\"` only to cite an added line in `{{review_dir}}/delta.patch` that caused an interaction finding. `matches` and `regresses` use existing IDs such as `F-3`. Include one pattern per root cause, with every located instance. Missing or unknown severity is treated as unclassified and blocks. For every ledger finding claimed fixed, include a resolution (`finding` is the ledger ID, `note` is optional) with status `resolved` or `unresolved`; omitted answers remain unverified. You may also resolve any other open ledger finding you verify fixed. Findings the ledger shows as withdrawn, accepted or deferred are closed and need no resolution.\n\nScope check: every hunk in `{{review_dir}}/delta.patch` must trace to a `done_when` item of the Change Brief below, whatever skills are loaded. Record each hunk that traces to no `done_when` item, including unrelated refactors, separate bug fixes, debug prints, whitespace and docstring churn, as a finding with key `out-of-scope-hunk`, severity `P1` and origin `introduced`.\n\n", round)
	if len(leadInstructions) > 0 {
		builder.WriteString("## Lead instructions delivered before this Change completion\n\nThese instructions may change the Change Task's scope. Apply them in delivery order; later instructions may supersede earlier ones. Judge scope against these instructions and the Change Brief.\n\n")
		for _, instruction := range leadInstructions {
			fmt.Fprintf(&builder, "> %s\n\n", strings.ReplaceAll(instruction, "\n", "\n> "))
		}
	}
	var conflicted []string
	for _, scope := range scopes {
		for _, conflict := range scope.Conflicts {
			if workspace {
				conflict = scope.Binding.Repository + "/" + conflict
			}
			conflicted = append(conflicted, "`"+conflict+"`")
		}
	}
	if len(conflicted) > 0 {
		fmt.Fprintf(&builder, "Conflicted paths: %s. The previous reviewed head conflicts with the target on these paths, so `{{review_dir}}/delta.patch` leaves them out. Review them in `{{review_dir}}/cumulative.patch`.\n\n", strings.Join(conflicted, ", "))
	}
	for _, input := range plan.Inputs {
		if input.Role != "brief" {
			continue
		}
		label, text := briefFixerSection(&plan)
		if label == "Intent (User words verbatim; Goal and Lead assumptions are Lead text)" {
			fmt.Fprintf(&builder, "## %s\n\n%s\n\n## Change Brief (Lead text)\n\n%s", label, text, withoutBriefSection(string(input.Bytes), "Intent"))
		} else {
			fmt.Fprintf(&builder, "## Change Brief (verbatim)\n\n%s", input.Bytes)
		}
		break
	}
	return []byte(builder.String())
}

func admittedReviewRoundFiles(plan taskplan.Plan) map[string][]byte {
	files := make(map[string][]byte)
	for _, input := range plan.Inputs {
		if input.Role == "review-round-file" {
			files[input.Source] = input.Bytes
		}
	}
	return files
}

func reviewRoundPlanInputs(files map[string][]byte) []taskplan.Input {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	inputs := make([]taskplan.Input, 0, len(names))
	for _, name := range names {
		inputs = append(inputs, taskplan.Select("review-round-file", name, files[name]))
	}
	return inputs
}

func writeReviewRoundFiles(taskHome string, files map[string][]byte) error {
	if err := os.MkdirAll(filepath.Join(taskHome, "review", "guidance"), 0o700); err != nil {
		return err
	}
	for name, contents := range files {
		clean := path.Clean(filepath.ToSlash(name))
		if clean == "review" || !strings.HasPrefix(clean, "review/") || path.IsAbs(clean) || strings.HasPrefix(clean, "../") {
			return fmt.Errorf("invalid generated Review Round file path %q", name)
		}
		destination := filepath.Join(taskHome, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(destination, contents, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func mapReviewRoundAdmissionError(err error) error {
	switch {
	case errors.Is(err, store.ErrReviewRoundActive):
		return axi.Failure("review_round_active", "another Review Round is already active for this Change Task", false, "Wait for the active Review Task to finish or become void")
	case errors.Is(err, store.ErrReviewRoundUnchanged):
		return axi.Failure("review_round_unchanged", "the Change head is unchanged since its last verdict or is already covered by a carry", false)
	case errors.Is(err, store.ErrReviewRoundCap):
		return axi.Failure("review_round_cap", "the frozen Review Round cap has been reached", false)
	case errors.Is(err, store.ErrReviewRoundNumber):
		return axi.Failure("review_round_changed", "Review Round state changed during admission", true, "Retry `posse review start`; Posse will recompute the next round")
	default:
		return err
	}
}

func autoStartReviewLoop(plan *taskplan.Plan) bool {
	return plan != nil && plan.Review != "none" && plan.ValidationLoops != nil && plan.ValidationLoops.Review.Enabled && plan.ValidationLoops.Review.AutoStart
}

func autoStartReviewerUnavailable(err error) (*axi.Error, bool) {
	var failure *axi.Error
	if !errors.As(err, &failure) {
		return nil, false
	}
	switch failure.Code {
	case "review_identity_ineligible", "profile_required", "profile_unknown", "kind_disabled":
		return failure, true
	default:
		return failure, false
	}
}

// autoStartReviewProfile returns the Profile auto-start passes to `posse
// review start`: empty when dispatch resolves one Profile, otherwise the one
// Profile among unconditional type="review" rule candidates whose launch
// starts a fresh session. It never chooses a conditional candidate or a
// default meant for other work, and fails with profile_required when no such
// candidate exists or several distinct ones are eligible.
func (s *Service) autoStartReviewProfile(ctx context.Context, project store.Project, home string) (string, error) {
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return "", err
	}
	return s.autoStartReviewProfileFor(ctx, project, cfg)
}

func (s *Service) autoStartReviewProfileFor(ctx context.Context, project store.Project, cfg config.Config) (string, error) {
	resolution, resolveErr := s.resolveDispatch(ctx, project, cfg, "review", "")
	var profileErr *dispatch.ProfileError
	if resolveErr != nil && (!errors.As(resolveErr, &profileErr) || profileErr.Code != "profile_required" || len(profileErr.Candidates) == 0) {
		return "", profileError(resolveErr)
	}
	refusal := func(resolution dispatch.Resolution) string {
		kind, found := cfg.Kinds[resolution.Resolved.Kind]
		if !found {
			return "unknown agent kind " + resolution.Resolved.Kind
		}
		return reviewSessionOverrideReason(resolution.Resolved.Kind, workerAgentArgs(resolution.Resolved, kind, ""))
	}
	var rejected []string
	if resolveErr == nil {
		if reason := refusal(resolution); reason != "" {
			rejected = append(rejected, fmt.Sprintf("%s (%s)", resolution.Profile, reason))
		}
	} else {
		var reviewDefaults []dispatch.Candidate
		for _, candidate := range profileErr.Candidates {
			if candidate.Default && candidate.Scope == "type=review" {
				reviewDefaults = append(reviewDefaults, candidate)
			}
		}
		if len(reviewDefaults) == 0 {
			return "", reviewProfileUndecided("no review_loop.profile or unconditional type=\"review\" Dispatch Rule chooses a reviewer", profileErr.Candidates)
		}
		var eligible []dispatch.Candidate
		var checked []string
		for _, candidate := range reviewDefaults {
			if slices.Contains(checked, candidate.Profile) {
				continue
			}
			checked = append(checked, candidate.Profile)
			reason := ""
			if candidateResolution, err := s.resolveDispatch(ctx, project, cfg, "review", candidate.Profile); err != nil {
				reason = err.Error()
			} else {
				reason = refusal(candidateResolution)
			}
			if reason == "" {
				eligible = append(eligible, candidate)
				continue
			}
			rejected = append(rejected, fmt.Sprintf("%s (%s)", candidate.Profile, reason))
		}
		switch len(eligible) {
		case 0:
		case 1:
			return eligible[0].Profile, nil
		default:
			return "", reviewProfileUndecided("several unconditional type=\"review\" Dispatch Rule Profiles can review", eligible)
		}
	}
	if len(rejected) > 0 {
		return "", axi.Failure("review_identity_ineligible", "no reviewer candidate starts a fresh Review session: "+strings.Join(rejected, ", "), false)
	}
	return "", nil
}

func reviewProfileUndecided(reason string, candidates []dispatch.Candidate) error {
	var names []string
	help := []string{}
	for _, candidate := range candidates {
		if !slices.Contains(names, candidate.Profile) {
			names = append(names, candidate.Profile)
		}
		help = append(help, candidateHelp(candidate))
	}
	help = append(help, "Set `review_loop.profile`, or leave one Profile in `type = \"review\"` Dispatch Rules without `when`, to let auto-start choose a reviewer")
	return axi.Failure("profile_required", reason+", and Posse does not choose among "+strings.Join(names, ", ")+"; set review_loop.profile", false, help...)
}

// recordAutoStartReviewerReadiness raises one Notice per reviewed head, so a
// new head that is still skipped reaches the Lead again.
func recordAutoStartReviewerReadiness(ctx context.Context, db *store.DB, project store.Project, change store.Task, targets []store.ReviewTarget, failure *axi.Error) error {
	heads := make([]string, len(targets))
	for i, target := range targets {
		heads[i] = target.Repository + "@" + shortSHA(target.Commit)
	}
	head := strings.Join(heads, ", ")
	var found bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notices WHERE project_id=? AND task_id=? AND kind='review_auto_start_skipped' AND json_valid(data_json) AND json_extract(data_json,'$.head')=?)`, project.ID, change.ID, head).Scan(&found); err != nil || found {
		return err
	}
	summary := fmt.Sprintf("%s: Review auto-start skipped at %s because no eligible reviewer is available: %s. Configure a reviewer Profile, then run `posse review start %s --profile <profile>`.", change.Title, head, failure.Message, taskIDString(change.Seq))
	data := marshalJSON(map[string]any{"head": head, "reason_code": failure.Code, "reason": failure.Message, "help": failure.Help})
	_, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: change.ID, Kind: "review_auto_start_skipped", Summary: summary, DataJSON: data})
	return err
}

func greenhouseLatestFailure(summary string) string {
	if index := strings.LastIndex(summary, "Latest failure: "); index >= 0 {
		summary = summary[index+len("Latest failure: "):]
	}
	if strings.HasPrefix(summary, "Greenhouse parallel review failed for ") {
		if index := strings.Index(summary, ": "); index >= 0 {
			summary = summary[index+2:]
		}
	}
	return summary
}

func greenhouseReviewFenced(ctx context.Context, db *store.DB, project store.Project, change store.Task) (bool, error) {
	current, err := db.TaskByID(ctx, project.ID, change.ID)
	if err != nil {
		return false, err
	}
	if current.State == store.StateTornDown {
		return true, nil
	}
	intent, err := db.IntentByTask(ctx, change.ID)
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return intent.Command == "teardown", nil
}

func recordEmptyGreenhouseVerdict(ctx context.Context, db *store.DB, project store.Project, change store.Task, target store.ReviewTarget) (bool, error) {
	repository := ""
	if project.IsWorkspace() {
		repository = target.Repository
	}
	if !taskUsesGreenhouseReviewProvider(change, config.Config{}, repository) || !fullPipelineSelected(change, repository) {
		return false, nil
	}
	member, err := greenhouseTaskMember(ctx, db, project, change, target.Repository)
	if err != nil {
		return false, err
	}
	if change.BaseRef != "" {
		count, err := commitsAheadOfBase(ctx, member.worktree, change.BaseRef)
		if err != nil {
			return false, err
		}
		if count == "0" {
			return false, nil
		}
	}
	branchHead, err := taskBranchAuthorHead(ctx, member.root, change.Branch)
	if err != nil {
		return false, err
	}
	if branchHead != target.Commit {
		return false, nil
	}
	providerTarget, err := greenhouseTarget(ctx, member)
	if err != nil {
		return false, err
	}
	reviewBase, err := greenhouseReviewBase(ctx, member.worktree, providerTarget, target.Commit)
	if err != nil {
		return false, err
	}
	command := exec.CommandContext(ctx, "git", "-C", member.worktree, "diff", "--quiet", reviewBase, target.Commit)
	if err := command.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("check Greenhouse review diff %s..%s: %w", reviewBase, target.Commit, err)
	}
	plan, err := change.AdmittedPlan()
	if err != nil {
		return false, err
	}
	grant := fmt.Sprintf("empty-diff/%d/%s/%s", change.ID, target.Repository, target.Commit)
	if revision := plan.ScopeRevision(); revision > 0 {
		grant += fmt.Sprintf("/scope-%d", revision)
	}
	verdict := store.Verdict{
		TaskID: change.ID, Repository: target.Repository, Provider: store.GreenhouseReviewProvider,
		Protocol: "2", Grant: grant,
		Head: target.Commit, Target: providerTarget, ReviewBase: reviewBase, Outcome: "clean", Mode: "gate", ScopeRevision: plan.ScopeRevision(),
	}
	_, err = db.RecordGreenhouseVerdict(ctx, verdict, func(ctx context.Context) (string, error) {
		return taskBranchAuthorHead(ctx, member.root, change.Branch)
	})
	return err == nil, err
}

func (s *Service) startParallelGreenhouseReviews(ctx context.Context, db *store.DB, home string, project store.Project, change store.Task, targets []store.ReviewTarget) error {
	return s.startParallelGreenhouseReviewsTracked(ctx, db, home, project, change, targets, nil, false)
}

func (s *Service) startParallelGreenhouseReviewsTracked(ctx context.Context, db *store.DB, home string, project store.Project, change store.Task, targets []store.ReviewTarget, started *bool, explicitStart bool) error {
	for _, target := range targets {
		if !explicitStart {
			waived, err := hasReviewWaiver(ctx, db, change.ID, target.Repository, target.Commit)
			if err != nil {
				return err
			}
			if waived {
				continue
			}
			empty, err := recordEmptyGreenhouseVerdict(ctx, db, project, change, target)
			if err != nil {
				return err
			}
			if empty {
				continue
			}
		}
		roundDir := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(change.Seq), "greenhouse")
		lock, busy, err := acquireParallelReviewLock(parallelReviewLockPath(roundDir, target.Repository))
		if err != nil {
			return err
		}
		if busy {
			continue
		}
		if fenced, err := greenhouseReviewFenced(ctx, db, project, change); err != nil || fenced {
			_ = releaseParallelReviewLock(lock)
			if err != nil {
				return err
			}
			continue
		}
		requests, err := db.GreenhouseReviewRequests(ctx, project.ID)
		if err != nil {
			_ = releaseParallelReviewLock(lock)
			return err
		}
		failures, lastFailedAt := repeatedGreenhouseReviewFailures(requests, change.ID, target.Repository, target.Commit)
		lastFailure, hasFailureNotice, err := db.GreenhouseFailureNoticeSummary(ctx, change.ID, target.Repository, target.Commit)
		if err != nil {
			_ = releaseParallelReviewLock(lock)
			return err
		}
		latestFailure := greenhouseLatestFailure(lastFailure)
		pendingPath := filepath.Join(roundDir, target.Repository+".pending.json")
		pendingGrant, err := parallelPendingGrant(pendingPath)
		if err != nil {
			_ = releaseParallelReviewLock(lock)
			return err
		}
		restarted := false
		if pendingGrant != "" {
			runtime, _, err := greenhouse.PendingRuntime(pendingPath)
			if err != nil || runtime != (greenhouse.ReviewRuntime{}) {
				_ = releaseParallelReviewLock(lock)
				if err != nil {
					return err
				}
				if explicitStart {
					return axi.Failure("greenhouse_runtime_conflict", "this Member has a pending isolated Greenhouse review", false, "Continue with `posse _greenhouse review` and the original --greenhouse-binary and --greenhouse-home")
				}
				continue
			}
			restarted, err = db.GreenhouseReviewRestartedSince(ctx, change.ID, target.Repository, target.Commit, pendingGrant, lastFailedAt)
			if err != nil {
				_ = releaseParallelReviewLock(lock)
				return err
			}
		}
		if !explicitStart && !restarted && failures >= greenhouseReviewFailureLimit && !transientGreenhouseFailure(errors.New(latestFailure)) {
			reason := "Needs a decision: split the change or land it another way. Latest failure: " + latestFailure
			if !hasFailureNotice {
				reason = "Needs a decision: split the change or land it another way. The latest Greenhouse review failed, but Posse could not retrieve its failure reason."
			}
			_, err := db.CreateGreenhouseNeedsDecisionNoticeOnce(ctx, project.ID, change.ID, target.Repository, target.Commit, reason)
			_ = releaseParallelReviewLock(lock)
			if err != nil {
				return err
			}
			continue
		}
		if hasFailureNotice && reviewerSizeFailure(errors.New(latestFailure)) {
			_ = releaseParallelReviewLock(lock)
			continue
		}
		retryBackoff := !explicitStart || transientGreenhouseFailure(errors.New(latestFailure)) || greenhouseReviewHasRefusedRequest(requests, change.ID, target.Repository, target.Commit)
		if !restarted && retryBackoff && time.Now().UnixMilli() < greenhouseReviewRetryAt(requests, change.ID, target.Repository, target.Commit) {
			_ = releaseParallelReviewLock(lock)
			continue
		}
		exists, err := db.HasCurrentGreenhouseReviewRequest(ctx, change.ID, target.Repository, target.Commit)
		if err != nil {
			_ = releaseParallelReviewLock(lock)
			return err
		}
		hasPending, err := parallelReviewPending(pendingPath)
		if err != nil {
			_ = releaseParallelReviewLock(lock)
			return err
		}
		ownerPath := parallelReviewOwnerPath(roundDir, target.Repository)
		owner, err := readParallelReviewOwner(ownerPath)
		if err != nil {
			_ = releaseParallelReviewLock(lock)
			return err
		}
		action := nextParallelReviewAction(exists, hasPending)
		if action == parallelReviewSkip {
			if err := os.Remove(ownerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				_ = releaseParallelReviewLock(lock)
				return err
			}
			_ = releaseParallelReviewLock(lock)
			continue
		}
		requestHead, requestStarted := parallelRequestMetadata(target.Commit, time.Now().UnixMilli(), hasPending, owner)
		if explicitStart {
			if err := db.RecordGreenhouseReviewRetry(ctx, change.ID, target.Repository, target.Commit, time.Now().UnixMilli()); err != nil {
				_ = releaseParallelReviewLock(lock)
				return err
			}
		}
		recordFailure := func(reason string) error {
			if err := db.RecordGreenhouseReviewRequest(ctx, store.GreenhouseReviewRequest{ProjectID: project.ID, TaskID: change.ID, Repository: target.Repository, RequestedHead: requestHead, Provider: store.GreenhouseReviewProvider, RequestedAt: requestStarted, SettledAt: time.Now().UnixMilli(), Outcome: "failed"}); err != nil {
				return err
			}
			_, err := db.CreateGreenhouseFailureNoticeOnce(ctx, project.ID, change.ID, target.Repository, requestHead, reason)
			return err
		}
		if owner != nil && owner.Head == target.Commit && !parallelReviewOwnerProcessAlive(owner.PID) {
			reason := fmt.Sprintf("Greenhouse review owner process %d exited before recording a Verdict; retry `posse review start %s`", owner.PID, taskIDString(change.Seq))
			if err := recordFailure(reason); err != nil {
				_ = releaseParallelReviewLock(lock)
				return err
			}
			if !explicitStart {
				requests, err = db.GreenhouseReviewRequests(ctx, project.ID)
				if err != nil {
					_ = releaseParallelReviewLock(lock)
					return err
				}
				failures, _ = repeatedGreenhouseReviewFailures(requests, change.ID, target.Repository, target.Commit)
				if failures >= greenhouseReviewFailureLimit {
					_, err = db.CreateGreenhouseNeedsDecisionNoticeOnce(ctx, project.ID, change.ID, target.Repository, target.Commit, "Needs a decision: split the change or land it another way. Latest failure: "+reason)
					_ = releaseParallelReviewLock(lock)
					if err != nil {
						return err
					}
					continue
				}
			}
		}
		args := []string{"_greenhouse", "review", taskIDString(change.Seq), "--head", target.Commit, "--parallel-owner", ownerPath, "--parallel-lock-fd", "3"}
		if restarted {
			args = append(args, "--follow-grant", pendingGrant)
		}
		if token := os.Getenv(watchRuntimeTokenEnv); token != "" {
			watch, err := db.WatchRuntime(ctx, project.ID)
			if err != nil {
				_ = releaseParallelReviewLock(lock)
				return err
			}
			projectID := os.Getenv(watchRuntimeProjectEnv)
			startedAt := os.Getenv(watchRuntimeStartedEnv)
			started, parseErr := strconv.ParseInt(startedAt, 10, 64)
			if projectID == strconv.FormatInt(project.ID, 10) && watch.PID == os.Getpid() && watch.Token == token && parseErr == nil && watch.StartedAt == started && watchRuntimeProcessHealthy(home, project.ID, watch) {
				args = append(args, "--watch-project-id", projectID, "--watch-token", token, "--watch-started-at", startedAt, "--watch-pid", strconv.Itoa(watch.PID))
			}
		}
		if project.IsWorkspace() {
			args = append(args, "--repo", target.Repository)
		}
		command, err := selfExecCommand(args...)
		if err != nil {
			_ = releaseParallelReviewLock(lock)
			if recordErr := recordFailure(err.Error()); recordErr != nil {
				return recordErr
			}
			continue
		}
		command.Dir = project.Root
		command.Env = os.Environ()
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		command.ExtraFiles = []*os.File{lock}
		logDir := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(change.Seq), "greenhouse")
		if err := os.MkdirAll(logDir, 0o700); err != nil {
			_ = releaseParallelReviewLock(lock)
			if recordErr := recordFailure(err.Error()); recordErr != nil {
				return recordErr
			}
			continue
		}
		log, err := os.OpenFile(filepath.Join(logDir, target.Repository+".parallel.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			_ = releaseParallelReviewLock(lock)
			if recordErr := recordFailure(err.Error()); recordErr != nil {
				return recordErr
			}
			continue
		}
		command.Stdout, command.Stderr = log, log
		if fenced, err := greenhouseReviewFenced(ctx, db, project, change); err != nil || fenced {
			log.Close()
			_ = releaseParallelReviewLock(lock)
			if err != nil {
				return err
			}
			continue
		}
		if err := writeParallelReviewOwner(ownerPath, parallelReviewOwner{PID: os.Getpid(), Head: requestHead, RequestedAt: requestStarted}); err != nil {
			log.Close()
			_ = releaseParallelReviewLock(lock)
			if recordErr := recordFailure(err.Error()); recordErr != nil {
				return recordErr
			}
			continue
		}
		if err := command.Start(); err != nil {
			log.Close()
			_ = releaseParallelReviewLock(lock)
			if recordErr := recordFailure(err.Error()); recordErr != nil {
				return recordErr
			}
			continue
		}
		_ = log.Close()
		if err := writeParallelReviewOwner(ownerPath, parallelReviewOwner{PID: command.Process.Pid, Head: requestHead, RequestedAt: requestStarted}); err != nil {
			_ = command.Process.Kill()
			_ = command.Wait()
			_ = os.Remove(ownerPath)
			_ = releaseParallelReviewLock(lock)
			if recordErr := recordFailure(err.Error()); recordErr != nil {
				return recordErr
			}
			continue
		}
		if fenced, err := greenhouseReviewFenced(ctx, db, project, change); err != nil || fenced {
			_ = command.Process.Kill()
			_ = command.Wait()
			_ = os.Remove(ownerPath)
			_ = releaseParallelReviewLock(lock)
			if err != nil {
				return err
			}
			continue
		}
		_ = lock.Close()
		if started != nil {
			*started = true
		}
		go func() { _ = command.Wait() }()
	}
	return nil
}

func (s *Service) maybeAutoStartReviewRound(ctx *axi.Context, db *store.DB, home string, project store.Project, change store.Task) (bool, error) {
	plan, err := change.AdmittedPlan()
	if err != nil {
		return false, admittedPlanFailure(err)
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return false, err
	}
	greenhouseGate := taskUsesGreenhouseReviewProvider(change, cfg, "")
	parallel := plan != nil && plan.ValidationLoops != nil && plan.ValidationLoops.ReviewParallel == "greenhouse"
	if !parallel && !greenhouseGate && !autoStartReviewLoop(plan) {
		return false, nil
	}
	targets, err := changeCandidateTargets(ctx.Context, db, project, change)
	if err != nil {
		return false, err
	}
	if project.IsWorkspace() {
		taskRepos, err := db.TaskRepos(ctx.Context, change.ID)
		if err != nil {
			return false, err
		}
		gated := make(map[string]string, len(taskRepos))
		for _, repo := range taskRepos {
			gated[repo.Repo] = repo.GatedSHA
		}
		for _, target := range targets {
			if gated[target.Repository] == "" || gated[target.Repository] != target.Commit {
				return false, nil
			}
		}
	} else if len(targets) != 1 || change.GatedSHA == "" || targets[0].Commit != change.GatedSHA {
		return false, nil
	}
	if !autoStartReviewLoop(plan) || greenhouseGate {
		if parallel || greenhouseGate {
			if err := s.startParallelGreenhouseReviews(ctx.Context, db, home, project, change, targets); err != nil {
				return false, err
			}
		}
		return false, nil
	}
	if covered, err := db.ReviewTargetsCovered(ctx.Context, change.ID, targets); err != nil || covered {
		return false, err
	}
	profile, err := s.autoStartReviewProfile(ctx.Context, project, home)
	if err == nil {
		err = s.startReviewRound(ctx, db, home, project, change, profile, "", false)
	}
	if failure, unavailable := autoStartReviewerUnavailable(err); unavailable {
		if noticeErr := recordAutoStartReviewerReadiness(ctx.Context, db, project, change, targets, failure); noticeErr != nil {
			return false, noticeErr
		}
		return false, nil
	}
	var failure *axi.Error
	if errors.As(err, &failure) && (failure.Code == "review_round_unchanged" || failure.Code == "review_round_active") {
		return false, nil
	}
	return err == nil, err
}
