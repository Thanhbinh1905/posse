package taskplan_test

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func request(taskType string) taskplan.Request {
	text := "---\r\ntype: " + taskType + "\r\ntitle: Existing contract\r\ndone_when: checked\r\n"
	if taskType == "review" {
		text += "review_of: t3\r\n"
	}
	text += "---\r\nUser words: \"Keep this exact.\"\r\n"
	r := taskplan.Request{Brief: taskplan.Select("brief", "brief.md", []byte(text)),
		Execution: taskplan.Execution{Scope: "repo", Base: "main", Target: "main"},
		Launch:    taskplan.Launch{ProfileName: "deep", Profile: config.Profile{Kind: "pi", Model: "configured-model", Args: []string{"--name", "worker"}}, Args: []string{"--model", "configured-model"}, ModelKnown: true, ConfiguredModel: "configured-model"},
		Review:    "none", Delivery: "local", Autonomy: config.Autonomy{Review: "ask", Merge: "ask"}, ProseLanguage: "vi",
		Paths: taskplan.Paths{Scratch: "/managed/scratch/shop/{task}", Output: "/managed/projects/shop/tasks/{task}"}}
	if taskType == "review" {
		r.ReviewOf = 3
	}
	return r
}

func TestHistoricalWorkflowPlanStillDecodes(t *testing.T) {
	plan, err := taskplan.Resolve(request("change"))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var historical map[string]any
	if err := json.Unmarshal([]byte(encoded), &historical); err != nil {
		t.Fatal(err)
	}
	historical["version"] = float64(9)
	historical["inputs"].([]any)[0].(map[string]any)["bytes"] = []byte("---\ntype: change\ntitle: Historical staged Task\ndone_when: old plan loads\nworkflow_run: w1\nstage: Build\n---\n")
	historical["inputs"].([]any)[0].(map[string]any)["sha256"] = taskplan.Select("brief", "brief.md", []byte("---\ntype: change\ntitle: Historical staged Task\ndone_when: old plan loads\nworkflow_run: w1\nstage: Build\n---\n")).SHA256
	historical["workflow"] = json.RawMessage(`{"name":"legacy","run_id":"w1","stage_name":"Build","stage_index":0,"profile":{"stages":[{"name":"Build","task_type":"change"}]}}`)
	data, err := json.Marshal(historical)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := taskplan.Decode(string(data))
	if err != nil {
		t.Fatalf("historical workflow plan did not decode: %v", err)
	}
	preserved, err := decoded.Encode()
	if err != nil || preserved != string(data) {
		t.Fatalf("historical workflow plan did not round-trip unchanged: %v", err)
	}

	historical["version"] = float64(taskplan.Version)
	current, err := json.Marshal(historical)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taskplan.Decode(string(current)); err == nil || !strings.Contains(err.Error(), "staged workflows were removed") {
		t.Fatalf("new plan admitted historical workflow data: %v", err)
	}
}

func TestGreenhouseDeliveryFreezesPrepublicationReviewAndPRDelivery(t *testing.T) {
	r := request("change")
	r.Delivery = "greenhouse"
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatalf("resolve Greenhouse delivery: %v", err)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := taskplan.Decode(encoded)
	if err != nil || decoded.Delivery != "pr" || decoded.Review != "full-pipeline" || decoded.ReviewProvider != "greenhouse" {
		t.Fatalf("Greenhouse delivery did not freeze prepublication gates: %#v, %v", decoded, err)
	}
}

func TestBriefCannotLowerGreenhouseProjectDelivery(t *testing.T) {
	r := request("change")
	r.Delivery, r.Review, r.ReviewProvider = "greenhouse", "full-pipeline", "greenhouse"
	r.Brief = taskplan.Select("brief", "delivery.md", []byte("---\ntype: change\ntitle: Delivery\ndone_when: checked\ndelivery: pr\n---\n"))

	plan, err := taskplan.Resolve(r)
	if err == nil && (plan.Delivery != "pr" || plan.Review != "full-pipeline" || plan.ReviewProvider != "greenhouse") {
		t.Fatalf("Brief lowered Greenhouse Project gates: %#v", plan)
	}
	if err != nil && !strings.Contains(err.Error(), "cannot loosen the Project delivery") {
		t.Fatalf("unexpected delivery error: %v", err)
	}
}

func TestWorkspaceBriefCannotLowerGreenhouseMemberDelivery(t *testing.T) {
	r := request("change")
	r.Delivery = "pr"
	r.Execution.Scope = "workspace"
	r.Execution.Members = []taskplan.Member{{Name: "api", Path: "api", Delivery: "greenhouse", Review: "full-pipeline", ReviewProvider: "greenhouse"}}
	r.Brief = taskplan.Select("brief", "delivery.md", []byte("---\ntype: change\ntitle: Delivery\ndone_when: checked\ndelivery: pr\n---\n"))

	if _, err := taskplan.Resolve(r); err == nil || !strings.Contains(err.Error(), "cannot loosen the Project delivery") {
		t.Fatalf("workspace Brief lowered Greenhouse Member delivery: %v", err)
	}
}

func TestExplicitBriefDeliveryDrivesTheFrozenGates(t *testing.T) {
	for _, tc := range []struct {
		delivery, review, provider string
	}{
		{"greenhouse", "full-pipeline", "greenhouse"},
		{"pr", "none", "builtin"},
		{"local", "none", "builtin"},
	} {
		r := request("change")
		r.Review, r.ReviewProvider, r.Delivery = "full-pipeline", "greenhouse", "greenhouse"
		r.UserChoice = &taskplan.UserChoice{Quote: "The User selected this delivery.", Actor: "lead", Source: "start --user-approved"}
		r.Brief = taskplan.Select("brief", "delivery.md", []byte("---\ntype: change\ntitle: Delivery\ndone_when: checked\ndelivery: "+tc.delivery+"\n---\n"))
		plan, err := taskplan.Resolve(r)
		expectedDelivery := tc.delivery
		if expectedDelivery == "greenhouse" {
			expectedDelivery = "pr"
		}
		if err != nil || plan.Delivery != expectedDelivery || plan.Review != tc.review || plan.ReviewProvider != tc.provider {
			t.Errorf("delivery %s produced %#v, err=%v", tc.delivery, plan, err)
		}
	}
}

func TestReviewProvidersAreFrozenPerPlanMember(t *testing.T) {
	r := request("change")
	r.ReviewProvider = "greenhouse"
	r.Execution.Scope = "workspace"
	r.Execution.Members = []taskplan.Member{
		{Name: "api", Path: "api", Base: "main", Target: "main", Delivery: "local", Review: "none", ReviewSource: "defaults.delivery", ReviewProvider: "builtin"},
		{Name: "worker", Path: "worker", Base: "main", Target: "main", Delivery: "local", Review: "none", ReviewSource: "defaults.delivery"},
	}
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	if plan.ReviewProvider != "greenhouse" || plan.Execution.Members[0].ReviewProvider != "builtin" || plan.Execution.Members[1].ReviewProvider != "greenhouse" {
		t.Fatalf("review providers were not frozen per Project and Member: %#v", plan)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := taskplan.Decode(encoded)
	if err != nil || restored.SHA256() != plan.SHA256() {
		t.Fatalf("review provider did not survive plan round-trip: %#v, %v", restored, err)
	}
}

func TestScopeAmendmentUsesFrozenReviewProvider(t *testing.T) {
	for _, tc := range []struct {
		name, provider, legacyProvider string
		wantAmendment                  bool
	}{
		{"explicit Greenhouse", "greenhouse", "", true},
		{"legacy Greenhouse", "", "greenhouse", true},
		{"explicit builtin overrides legacy Greenhouse", "builtin", "greenhouse", false},
		{"legacy builtin", "", "builtin", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := request("change")
			r.Review, r.Delivery, r.ReviewProvider = "full-pipeline", "pr", tc.provider
			r.ValidationLoops = &taskplan.ValidationLoops{
				Review: config.ReviewLoop{Enabled: true, MaxRounds: 3, BlockAt: "P1"}, ReviewProvider: tc.legacyProvider,
			}
			plan, err := taskplan.Resolve(r)
			if err != nil {
				t.Fatal(err)
			}
			if tc.provider == "" {
				plan.Version, plan.ReviewProvider = 7, ""
			}
			if err := plan.Validate(); err != nil {
				t.Fatalf("the original plan does not validate: %v", err)
			}
			amended, err := plan.AmendScope(taskplan.ScopeAmendment{
				Repository: "shop", Scope: "Add a filter", Quote: "Include the filter in the same PR.", Actor: "lead", Source: taskplan.ScopeAmendmentSource,
				PRURL: "https://github.com/acme/shop/pull/17", OldHead: strings.Repeat("a", 40), NewHead: strings.Repeat("b", 40),
			})
			if !tc.wantAmendment {
				if err == nil {
					t.Fatal("a builtin-review plan accepted a Greenhouse scope amendment")
				}
				return
			}
			if err != nil {
				t.Fatalf("scope amendment refused for a valid frozen Greenhouse plan: %v", err)
			}
			encoded, err := amended.Encode()
			if err != nil {
				t.Fatal(err)
			}
			restored, err := taskplan.Decode(encoded)
			if err != nil || restored.ScopeRevision() != 2 || restored.PreviousSHA256 != plan.SHA256() {
				t.Fatalf("amendment did not round-trip: revision %d, err %v", restored.ScopeRevision(), err)
			}
		})
	}
}

func TestReviewParallelIsFrozenWithValidationLoops(t *testing.T) {
	r := request("change")
	r.ValidationLoops = &taskplan.ValidationLoops{Review: config.ReviewLoop{Enabled: true, MaxRounds: 3, BlockAt: "P1", AutoStart: true}, ReviewProvider: "greenhouse", ReviewParallel: "greenhouse"}
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	r.ValidationLoops.ReviewParallel = ""
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := taskplan.Decode(encoded)
	if err != nil || decoded.ValidationLoops == nil || decoded.ValidationLoops.ReviewProvider != "greenhouse" || decoded.ValidationLoops.ReviewParallel != "greenhouse" {
		t.Fatalf("Greenhouse review settings were not frozen: %#v, %v", decoded.ValidationLoops, err)
	}
}

func TestFullPipelineReviewModeCanBeFrozenBeforeVPCRuntime(t *testing.T) {
	r := request("change")
	r.Review = "full-pipeline"
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatalf("resolve selectable full-pipeline mode: %v", err)
	}
	if plan.Review != "full-pipeline" {
		t.Fatalf("frozen review mode = %q", plan.Review)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if restored, err := taskplan.Decode(encoded); err != nil || restored.Review != "full-pipeline" {
		t.Fatalf("round-trip full-pipeline plan = %#v, err=%v", restored, err)
	}
}

func TestWorkflowExecutionPermissionIsFrozenAndDigestBound(t *testing.T) {
	nonPipeline := request("change")
	nonPipeline.WorkflowJobs = true
	withoutWorkflows, err := taskplan.Resolve(nonPipeline)
	if err != nil || withoutWorkflows.WorkflowJobs {
		t.Fatalf("workflow execution leaked into a non-full-pipeline plan: %#v err=%v", withoutWorkflows, err)
	}
	base := request("change")
	base.Review = "full-pipeline"
	disabled, err := taskplan.Resolve(base)
	if err != nil {
		t.Fatal(err)
	}
	enabledRequest := base
	enabledRequest.WorkflowJobs = true
	enabled, err := taskplan.Resolve(enabledRequest)
	if err != nil {
		t.Fatal(err)
	}
	if disabled.WorkflowJobs || !enabled.WorkflowJobs || disabled.SHA256() == enabled.SHA256() {
		t.Fatalf("workflow execution permission was not frozen into the plan: disabled=%#v enabled=%#v", disabled.WorkflowJobs, enabled.WorkflowJobs)
	}
	encoded, err := enabled.Encode()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := taskplan.Decode(encoded)
	if err != nil || !restored.WorkflowJobs || restored.SHA256() != enabled.SHA256() {
		t.Fatalf("workflow execution permission did not survive plan round-trip: %#v err=%v", restored, err)
	}
}

func TestLegacyBriefsResolveWithoutChangingInputsOrLaunchSettings(t *testing.T) {
	for _, taskType := range []string{"change", "research", "review"} {
		t.Run(taskType, func(t *testing.T) {
			r := request(taskType)
			plan, err := taskplan.Resolve(r)
			if err != nil {
				t.Fatal(err)
			}
			outcome := "report"
			if taskType == "change" {
				outcome = "change"
			}
			if plan.Version != taskplan.Version || plan.Revision != 1 || plan.Outcome != outcome || plan.Executor != "worker" || plan.Execution.Mode != "sandbox" || plan.Launch.ConfiguredModel != "configured-model" || plan.ProseLanguage != "vi" {
				t.Fatalf("unexpected legacy resolution: %#v", plan)
			}
			encoded, err := plan.Bind("t7").Encode()
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := taskplan.Decode(encoded)
			if err != nil || !bytes.Equal(decoded.Inputs[0].Bytes, r.Brief.Bytes) || decoded.Paths.Scratch != "/managed/scratch/shop/t7" || decoded.ProseLanguage != "vi" {
				t.Fatalf("lost selected bytes or bound paths: %#v %v", decoded, err)
			}
			r.Brief.Bytes[0] = '!'
			r.Launch.Profile.Args[0] = "edited"
			if plan.Inputs[0].Bytes[0] != '-' || plan.Launch.Profile.Args[0] != "--name" {
				t.Fatal("admitted plan aliases mutable caller inputs")
			}
		})
	}
}

func TestValidationLoopsFreezeConfigAndBriefCanOnlyTightenReviewRounds(t *testing.T) {
	loops := taskplan.ValidationLoops{
		Review: config.ReviewLoop{Enabled: true, MaxRounds: 3, BlockAt: "P1", AutoStart: true, Guidance: []string{"docs/review.md"}},
		CI:     config.CILoop{MaxFixRounds: 1, RerunCancelled: 2},
	}
	r := request("change")
	r.ValidationLoops = &loops
	r.Brief = taskplan.Select("brief", "change.md", []byte("---\ntype: change\ntitle: Frozen validation\ndone_when: checked\nreview_rounds: 2\n---\n"))
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	if plan.ValidationLoops == nil || plan.ValidationLoops.Review.MaxRounds != 3 || plan.ValidationLoops.BriefReviewRounds != 2 || plan.ValidationLoops.MaxReviewRounds() != 2 || plan.ValidationLoops.CI.RerunCancelled != 2 {
		t.Fatalf("validation loops were not frozen with the tightened review cap: %#v", plan.ValidationLoops)
	}
	loops.Review.MaxRounds = 1
	loops.Review.Guidance[0] = "changed.md"
	if plan.ValidationLoops.Review.MaxRounds != 3 || plan.ValidationLoops.BriefReviewRounds != 2 || plan.ValidationLoops.MaxReviewRounds() != 2 || plan.ValidationLoops.Review.Guidance[0] != "docs/review.md" {
		t.Fatalf("frozen plan followed mutable config: %#v", plan.ValidationLoops)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := taskplan.Decode(encoded)
	if err != nil || decoded.ValidationLoops.MaxReviewRounds() != 2 {
		t.Fatalf("frozen loops did not survive plan round-trip: %#v %v", decoded.ValidationLoops, err)
	}

	r.ValidationLoops = &taskplan.ValidationLoops{Review: config.ReviewLoop{Enabled: true, MaxRounds: 1, BlockAt: "P1"}}
	if _, err := taskplan.Resolve(r); err == nil || !strings.Contains(err.Error(), "cannot exceed") {
		t.Fatalf("Brief raised the configured review cap: %v", err)
	}
}

func TestLegacyPlansWithoutValidationLoopsKeepTheirOldContract(t *testing.T) {
	r := request("change")
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	if plan.ValidationLoops != nil {
		t.Fatalf("legacy plan unexpectedly enabled validation loops: %#v", plan.ValidationLoops)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := taskplan.Decode(encoded)
	if err != nil || decoded.ValidationLoops != nil || strings.Contains(encoded, "validation_loops") {
		t.Fatalf("legacy plan changed during round-trip: %#v %s %v", decoded.ValidationLoops, encoded, err)
	}
}

func TestFullPipelineSelectionIsFrozenAndLegacyLocalPlansRemainReadable(t *testing.T) {
	r := request("change")
	r.Review = "full-pipeline"
	plan, err := taskplan.Resolve(r)
	if err != nil || plan.Review != "full-pipeline" {
		t.Fatalf("full-pipeline was not frozen: %#v %v", plan, err)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := taskplan.Decode(encoded)
	if err != nil || restored.Review != "full-pipeline" {
		t.Fatalf("full-pipeline did not survive plan round-trip: %#v %v", restored, err)
	}

	legacy := request("change")
	legacyPlan, err := taskplan.Resolve(legacy)
	if err != nil {
		t.Fatal(err)
	}
	legacyPlan.Version, legacyPlan.Review, legacyPlan.Preferences[1].Value = 3, "local", "local"
	legacyBytes, err := legacyPlan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	legacyRestored, err := taskplan.Decode(legacyBytes)
	if err != nil || legacyRestored.Version != 3 || legacyRestored.Review != "local" {
		t.Fatalf("frozen legacy local plan changed: %#v %v", legacyRestored, err)
	}
}

func TestWorkspaceRootContextIsFrozenAndDefaultsToNone(t *testing.T) {
	r := request("research")
	r.Brief = taskplan.Select("brief", "brief.md", []byte("---\ntype: research\ntitle: Inspect workspace\ndone_when: report is saved\nroot_context: read-only\n---\n"))
	r.Execution.Scope = "workspace"
	plan, err := taskplan.Resolve(r)
	if err != nil || plan.Execution.RootContext != taskplan.RootContextReadOnly {
		t.Fatalf("selected root context = %#v, %v", plan.Execution, err)
	}

	r.Brief = taskplan.Select("brief", "brief.md", []byte("---\ntype: research\ntitle: Inspect workspace\ndone_when: report is saved\n---\n"))
	plan, err = taskplan.Resolve(r)
	if err != nil || plan.Execution.RootContext != taskplan.RootContextNone {
		t.Fatalf("implicit root context = %#v, %v", plan.Execution, err)
	}

	legacy := plan
	legacy.Execution.RootContext = ""
	encoded, err := legacy.Encode()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := taskplan.Decode(encoded)
	if err != nil || decoded.Execution.RootContext != "" {
		t.Fatalf("legacy workspace plan lost its implicit context: %#v, %v", decoded.Execution, err)
	}
}

func TestBindingTouchesOnlyTheDeclaredTaskComponent(t *testing.T) {
	r := request("change")
	r.Paths.Scratch = "/managed/{task}/scratch/shop/{task}"
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	bound := plan.Bind("t7").Bind("t7")
	if bound.Paths.Scratch != "/managed/{task}/scratch/shop/t7" || !bytes.Equal(bound.Inputs[0].Bytes, r.Brief.Bytes) {
		t.Fatalf("binding changed a selected source or managed home: %#v", bound)
	}
}

func TestResolveRejectsBriefsLargerThanInlinePlanLimit(t *testing.T) {
	r := request("change")
	r.Brief = taskplan.Select("brief", "brief.md", append(r.Brief.Bytes, bytes.Repeat([]byte("x"), (64<<10)+1-len(r.Brief.Bytes))...))
	if _, err := taskplan.Resolve(r); err == nil || !strings.Contains(err.Error(), "exceeds 64 KiB") {
		t.Fatalf("Resolve large Brief error = %v, want 64 KiB limit", err)
	}
}

func TestDecodeAcceptsContentAddressedInputReferences(t *testing.T) {
	plan, err := taskplan.Resolve(request("change"))
	if err != nil {
		t.Fatal(err)
	}
	plan.Inputs = append(plan.Inputs, taskplan.Select("review-round-file", "review/round.patch", bytes.Repeat([]byte{0x5a}, 1<<20)))
	digest := plan.SHA256()
	input := &plan.Inputs[len(plan.Inputs)-1]
	input.Path = "blobs/sha256/" + input.SHA256[:2] + "/" + input.SHA256
	input.Bytes = nil
	plan.AdmittedSHA256 = digest
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := taskplan.Decode(string(encoded))
	if err != nil {
		t.Fatalf("decode externalized plan: %v", err)
	}
	if decoded.SHA256() != digest || decoded.Inputs[len(decoded.Inputs)-1].Path == "" {
		t.Fatalf("externalized plan reference or admitted digest changed: %#v", decoded.Inputs[len(decoded.Inputs)-1])
	}
}

func TestSelectedBytesHaveStableDigestAndDetectMutation(t *testing.T) {
	input := taskplan.Select("selected", "source", []byte("abc"))
	if input.SHA256 != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("SHA-256=%s", input.SHA256)
	}
	r := request("change")
	r.Inputs = []taskplan.Input{taskplan.Select("preferences", "worker.md", []byte{0xff, 0, 13, 10})}
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := plan.Encode()
	restored, err := taskplan.Decode(data)
	if err != nil || !bytes.Equal(restored.Inputs[1].Bytes, []byte{0xff, 0, 13, 10}) {
		t.Fatalf("binary bytes changed: %#v %v", restored, err)
	}
	restored.Inputs[1].Bytes[0] = 0
	if err := restored.Validate(); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("modified selected bytes accepted: %v", err)
	}
}

func TestUnsupportedExecutionCombinationsAreRejected(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*taskplan.Request)
	}{
		{"executor mode", func(r *taskplan.Request) { r.Execution.Mode = "in-place" }},
		{"scope", func(r *taskplan.Request) { r.Execution.Scope = "remote" }},
		{"removed no-mistakes delivery", func(r *taskplan.Request) { r.Delivery = "no-mistakes" }},
		{"removed no-mistakes review", func(r *taskplan.Request) { r.Review = "no-mistakes" }},
		{"workspace missing members", func(r *taskplan.Request) { r.Execution.Scope = "workspace" }},
		{"repo members", func(r *taskplan.Request) {
			r.Execution.Members = []taskplan.Member{{Name: "api", Path: "api", Delivery: "local"}}
		}},
		{"review source", func(r *taskplan.Request) { r.Review = "invented" }},
		{"unproven grants", func(r *taskplan.Request) { r.Autonomy.Merge = "yolo" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := request("change")
			test.change(&r)
			if _, err := taskplan.Resolve(r); err == nil {
				t.Fatal("unsupported combination admitted")
			}
		})
	}
}

func TestStoredNoMistakesPlanStaysReadable(t *testing.T) {
	r := request("change")
	r.Delivery = "pr"
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	plan.Version, plan.Delivery, plan.Review = 5, "no-mistakes", "no-mistakes"
	plan.Preferences[0].Value, plan.Preferences[1].Value = "no-mistakes", "no-mistakes"
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := taskplan.Decode(string(data))
	if err != nil || stored.Delivery != "no-mistakes" || stored.Review != "no-mistakes" {
		t.Fatalf("stored no-mistakes plan unreadable: %#v %v", stored, err)
	}
	if encoded, err := stored.Encode(); err != nil || encoded != string(data) {
		t.Fatalf("stored no-mistakes plan bytes changed: %v", err)
	}
	plan.Version = taskplan.Version
	current, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taskplan.Decode(string(current)); err == nil || !strings.Contains(err.Error(), "no-mistakes was removed") {
		t.Fatalf("current plan admitted no-mistakes: %v", err)
	}
}

func TestBriefRejectsRemovedInPlaceExecution(t *testing.T) {
	for _, field := range []string{"execution: in-place\n", "paths: [src]\n"} {
		brief := taskplan.Select("brief", "legacy.md", []byte("---\ntype: change\ntitle: Update docs\ndone_when: checks pass\n"+field+"---\n"))
		r := request("change")
		r.Brief = brief
		if _, err := taskplan.Resolve(r); err == nil || !strings.Contains(err.Error(), "removed") {
			t.Errorf("expected removed-feature error for %q, got %v", field, err)
		}
	}
}

func TestScopedUserChoiceChangesPreferencesNeverGrants(t *testing.T) {
	r := request("change")
	r.Delivery, r.Review = "pr", "none"
	r.Brief = taskplan.Select("brief", "choice.md", []byte("---\ntype: change\ntitle: Choice\ndone_when: checked\ndelivery: local\n---\n"))
	if _, err := taskplan.Resolve(r); err == nil {
		t.Fatal("unapproved lighter preferences admitted")
	}
	r.UserChoice = &taskplan.UserChoice{Quote: "  Use local delivery.  ", Actor: "lead", Source: "start --user-approved"}
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Delivery != "local" || plan.Review != "none" || plan.Grants[1].Value != "ask" || plan.UserChoice.Quote != r.UserChoice.Quote || plan.UserChoice.BriefSHA256 != r.Brief.SHA256 {
		t.Fatalf("choice lost or escalated grants: %#v", plan)
	}
	if plan.Preferences[0].Name != "delivery" || !strings.Contains(plan.Preferences[0].Source, "User choice") {
		t.Fatalf("delivery preference source: %#v", plan.Preferences)
	}
	for _, field := range []string{"autonomy: { merge: auto }", "autonomy: { review: lead }", "gate: [evil]", "pool.setup: [evil]", "discard: true", "user_approved: forged"} {
		r.Brief = taskplan.Select("brief", "escalation.md", []byte("---\ntype: change\ntitle: Choice\ndone_when: checked\ndelivery: local\n"+field+"\n---\n"))
		if _, err := taskplan.Resolve(r); err == nil {
			t.Errorf("scoped choice authorized %s", field)
		}
	}
	plan.UserChoice.Quote = " "
	if err := plan.Validate(); err == nil {
		t.Fatal("blank provenance accepted")
	}
}

func TestAdmittedArgumentsUseFrozenVectorAndResumeTemplate(t *testing.T) {
	launch := taskplan.Launch{Args: []string{"--model", "original"}, Profile: config.Profile{Kind: "pi", Model: "not-re-rendered"}, Kind: config.Kind{ResumeArgs: []string{"--resume", "{session}"}}}
	got := launch.Arguments("own-session")
	if strings.Join(got, " ") != "--model original --resume own-session" {
		t.Fatalf("admitted args re-rendered: %#v", got)
	}
	got[0] = "edited"
	if launch.Args[0] != "--model" {
		t.Fatal("launch arguments alias caller")
	}
}

func TestLegacyReviewPlansKeepFrozenValues(t *testing.T) {
	for _, policy := range []string{"always", "on_risk", "never"} {
		r := request("change")
		plan, err := taskplan.Resolve(r)
		if err != nil {
			t.Fatal(err)
		}
		plan.Version, plan.Review = 1, policy
		plan.Preferences[1].Value = policy
		plan.Inputs[0] = taskplan.Select("brief", "old.md", []byte("---\ntype: change\ntitle: Old\ndone_when: checked\nreview: "+policy+"\n---\n"))
		data, err := plan.Encode()
		if err != nil {
			t.Fatal(err)
		}
		restored, err := taskplan.Decode(data)
		if err != nil || restored.Review != policy || restored.Version != 1 {
			t.Fatalf("legacy changed: %#v %v", restored, err)
		}
		plan.Version = taskplan.Version
		if err := plan.Validate(); err == nil {
			t.Fatal("legacy review admitted in a new plan")
		}
		r.Review = policy
		if _, err := taskplan.Resolve(r); err == nil {
			t.Fatal("legacy review resolved for new Task")
		}
	}
}

func TestBriefDeliveryOverridesWorkspaceMemberDelivery(t *testing.T) {
	r := request("change")
	r.Brief = taskplan.Select("brief", "members.md", []byte("---\ntype: change\ntitle: Member\ndone_when: checked\nrepos: [api]\ndelivery: greenhouse\n---\n"))
	r.Execution.Scope = "workspace"
	r.Execution.Members = []taskplan.Member{{Name: "api", Path: "api", Delivery: "local", Review: "none", ReviewSource: "repositories.api.delivery"}}
	plan, err := taskplan.Resolve(r)
	if err != nil || plan.Execution.Members[0].Delivery != "pr" || plan.Execution.Members[0].Review != "full-pipeline" || plan.Execution.Members[0].ReviewProvider != "greenhouse" || plan.Execution.Members[0].ReviewSource != "brief: members.md" {
		t.Fatalf("Brief Greenhouse delivery did not freeze workspace member gates: %#v %v", plan, err)
	}
}

func TestRepointDependencyRejectsExistingReplacementBeforeTarget(t *testing.T) {
	r := request("change")
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	plan.Dependencies = []dispatch.Dependency{{TaskID: "t2", Milestone: "landed"}, {TaskID: "t1", Milestone: "landed"}}
	plan = plan.Bind("t3")
	if _, err := plan.RepointDependency("t1", "t2", "landed"); err == nil || !strings.Contains(err.Error(), "already in the admitted plan") {
		t.Fatalf("re-point accepted duplicate Task ID when replacement precedes target: %v", err)
	}
}

func TestReconfigurationExtendsPlanWithoutReconstructingUnknownIdentity(t *testing.T) {
	r := request("change")
	r.Launch.ModelKnown, r.Launch.ConfiguredModel = false, ""
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	nextLaunch := plan.Launch
	nextLaunch.Profile.Model = "next-model"
	nextLaunch.ConfiguredModel, nextLaunch.ModelKnown = "next-model", true
	next, err := plan.Reconfigure(nextLaunch)
	if err != nil {
		t.Fatal(err)
	}
	if next.Revision != 2 || next.PreviousSHA256 != plan.SHA256() || next.SHA256() == plan.SHA256() || plan.Launch.ModelKnown || plan.Launch.ConfiguredModel != "" || !bytes.Equal(next.Inputs[0].Bytes, plan.Inputs[0].Bytes) {
		t.Fatalf("revision or unknown history changed: before=%#v after=%#v", plan, next)
	}
	if fields := next.ChangedFields(plan); !reflect.DeepEqual(fields, []string{"launch"}) {
		t.Fatalf("changed plan fields = %v, want [launch]", fields)
	}
}

func TestDeletesBranchOnMergeUsesFrozenValues(t *testing.T) {
	var legacy *taskplan.Plan
	if !legacy.DeletesBranchOnMerge("") {
		t.Fatal("a Task without an admitted plan must keep deleting merged branches")
	}
	off := false
	r := request("change")
	r.Execution.Scope = "workspace"
	r.Execution.Members = []taskplan.Member{{Name: "api", Path: "api", Base: "main", Target: "main", Delivery: "pr", DeleteBranchOnMerge: &off}, {Name: "web", Path: "web", Base: "main", Target: "main", Delivery: "pr"}}
	r.DeleteBranchOnMerge = true
	plan, err := taskplan.Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	if plan.DeletesBranchOnMerge("api") || !plan.DeletesBranchOnMerge("web") || !plan.DeletesBranchOnMerge("") {
		t.Fatalf("api=%v web=%v project=%v", plan.DeletesBranchOnMerge("api"), plan.DeletesBranchOnMerge("web"), plan.DeletesBranchOnMerge(""))
	}
	if older := (taskplan.Plan{}); !older.DeletesBranchOnMerge("") {
		t.Fatal("plans admitted before delete_branch_on_merge existed must delete")
	}
}
