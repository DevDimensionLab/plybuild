package agentregister

import (
	"reflect"
	"testing"
)

// Computed independently: "conv_" + hex of the first 16 bytes of SHA-256 over
// the NUL-joined parts (Python hashlib).
const (
	goldenPlannerConversation = "conv_d447649ddcf2dd4583af84e5c90a3b0d" // ply-conversation-v1, planner, ply, plyapp-plan
	goldenActorConversation   = "conv_7efb8548c8fddd5d8a7e18d8eea151ae" // ply-conversation-v1, actor, claude:s-1
)

func plannerPost(actor string) Record {
	r := registered(actor, "plyapp", "/work/plyapp-plan")
	r.Role, r.Repo = RolePlanner, "plyapp-plan"
	return r
}

func TestConversationIDsMatchTheGoldenVectors(t *testing.T) {
	if got := plannerConversationID("ply", "plyapp-plan"); got != goldenPlannerConversation {
		t.Fatalf("planner conversation %s, want %s", got, goldenPlannerConversation)
	}
	if got := actorConversationID("claude:s-1"); got != goldenActorConversation {
		t.Fatalf("actor conversation %s, want %s", got, goldenActorConversation)
	}
}

// P1: a restarted planner gets a new actor and keeps its conversation.
func TestPlannerKeepsItsConversationAcrossARestartWithANewActor(t *testing.T) {
	before := Merge([]Record{plannerPost("claude:old")}, Herdr{Agents: []LiveAgent{live("claude", "old", "w1:p1", "w1:t1", "/work/plyapp-plan")}}, nil, underWork)
	after := Merge([]Record{plannerPost("claude:old"), plannerPost("claude:new")}, Herdr{Agents: []LiveAgent{live("claude", "new", "w1:p2", "w1:t1", "/work/plyapp-plan")}}, nil, underWork)
	first, second := byActor(t, before, "claude:old"), byActor(t, after, "claude:new")
	if first.ConversationID != goldenPlannerConversation || second.ConversationID != goldenPlannerConversation {
		t.Fatalf("conversation before %q, after %q, want %s", first.ConversationID, second.ConversationID, goldenPlannerConversation)
	}
	if len(second.Deviations) != 0 {
		t.Fatalf("restarted planner deviations %v", second.Deviations)
	}
	// The gone post keeps a conversation of its own.
	if gone := byActor(t, after, "claude:old"); gone.ConversationID != actorConversationID("claude:old") {
		t.Fatalf("gone planner conversation %q", gone.ConversationID)
	}
}

// P2: a developer in the planner's repo has its own conversation.
func TestDeveloperInThePlannerRepoHasItsOwnConversation(t *testing.T) {
	developer := plannerPost("claude:s-1")
	developer.Role, developer.Name = "developer", "helper"
	herdr := Herdr{Agents: []LiveAgent{live("claude", "p", "w1:p1", "w1:t1", "/work/x"), live("claude", "s-1", "w1:p2", "w1:t2", "/work/x")}}
	agents := Merge([]Record{plannerPost("claude:p"), developer}, herdr, nil, underWork)
	if got := byActor(t, agents, "claude:s-1").ConversationID; got != goldenActorConversation {
		t.Fatalf("developer conversation %q, want %s", got, goldenActorConversation)
	}
	if got := byActor(t, agents, "claude:p").ConversationID; got != goldenPlannerConversation {
		t.Fatalf("planner conversation %q", got)
	}
}

// P3: two live planner posts of one (project, repo) both get their own
// conversation and duplicate_planner; a gone post does not count.
func TestTwoLivePlannersGetNeitherThePlannerConversation(t *testing.T) {
	records := []Record{plannerPost("claude:a"), plannerPost("codex:b"), plannerPost("claude:gone")}
	herdr := Herdr{Agents: []LiveAgent{live("claude", "a", "w1:p1", "w1:t1", "/work/x"), live("codex", "b", "w1:p2", "w1:t2", "/work/x")}}
	agents := Merge(records, herdr, nil, underWork)
	for _, actor := range []string{"claude:a", "codex:b"} {
		a := byActor(t, agents, actor)
		if a.ConversationID != actorConversationID(actor) {
			t.Errorf("%s conversation %q, want its own", actor, a.ConversationID)
		}
		// Both share the name too, so duplicate_name holds as before.
		if want := []string{DeviationDuplicateName, DeviationDuplicatePlanner}; !reflect.DeepEqual(a.Deviations, want) {
			t.Errorf("%s deviations %v, want %v", actor, a.Deviations, want)
		}
	}
	if got := byActor(t, agents, "claude:gone").Deviations; !reflect.DeepEqual(got, []string{DeviationGone}) {
		t.Errorf("gone deviations %v", got)
	}

	// One live planner and one gone: no duplicate.
	agents = Merge(records, Herdr{Agents: herdr.Agents[:1]}, nil, underWork)
	if a := byActor(t, agents, "claude:a"); a.ConversationID != goldenPlannerConversation || len(a.Deviations) != 0 {
		t.Fatalf("single live planner %q %v", a.ConversationID, a.Deviations)
	}
}

func TestPlannersInOtherReposOrProjectsAreNoDuplicates(t *testing.T) {
	other := plannerPost("codex:b")
	other.Repo = "ply-plan"
	elsewhere := plannerPost("codex:c")
	elsewhere.Project = "agents"
	herdr := Herdr{Agents: []LiveAgent{live("claude", "a", "w1:p1", "w1:t1", "/work/x"), live("codex", "b", "w1:p2", "w1:t2", "/work/x"), live("codex", "c", "w1:p3", "w1:t3", "/work/x")}}
	agents := Merge([]Record{plannerPost("claude:a"), other, elsewhere}, herdr, nil, underWork)
	want := map[string]string{
		"claude:a": goldenPlannerConversation,
		"codex:b":  plannerConversationID("ply", "ply-plan"),
		"codex:c":  plannerConversationID("agents", "plyapp-plan"),
	}
	for actor, conversation := range want {
		a := byActor(t, agents, actor)
		if a.ConversationID != conversation {
			t.Errorf("%s conversation %q, want %s", actor, a.ConversationID, conversation)
		}
		for _, deviation := range a.Deviations {
			if deviation == DeviationDuplicatePlanner {
				t.Errorf("%s has %s", actor, deviation)
			}
		}
	}
}

// Without project or repo a planner post has no planner key; it uses its actor.
func TestPlannerWithoutRepoOrProjectUsesItsActor(t *testing.T) {
	noRepo, noProject := plannerPost("claude:s-1"), plannerPost("claude:np")
	noRepo.Repo, noProject.Project, noProject.Name = "", "", "other"
	herdr := Herdr{Agents: []LiveAgent{live("claude", "s-1", "w1:p1", "w1:t1", "/work/x"), live("claude", "np", "w1:p2", "w1:t2", "/work/x")}}
	agents := Merge([]Record{noRepo, noProject}, herdr, nil, underWork)
	if a := byActor(t, agents, "claude:s-1"); a.ConversationID != goldenActorConversation || len(a.Deviations) != 0 {
		t.Fatalf("planner without repo %q %v", a.ConversationID, a.Deviations)
	}
	if a := byActor(t, agents, "claude:np"); a.ConversationID != actorConversationID("claude:np") {
		t.Fatalf("planner without project %q", a.ConversationID)
	}
}

// E: when Herdr did not answer, liveness is unknown, so a planner post gets no
// conversation and no duplicate_planner; every other post keeps its own.
func TestPlannerHasNoConversationWhileHerdrIsUnknown(t *testing.T) {
	developer := registered("claude:s-1", "helper", "/work/x")
	agents := Merge([]Record{plannerPost("claude:a"), plannerPost("codex:b"), developer}, Herdr{Error: "herdr_source_unavailable"}, nil, underWork)
	for _, actor := range []string{"claude:a", "codex:b"} {
		if a := byActor(t, agents, actor); a.ConversationID != "" || len(a.Deviations) != 0 {
			t.Errorf("%s conversation %q deviations %v", actor, a.ConversationID, a.Deviations)
		}
	}
	if got := byActor(t, agents, "claude:s-1").ConversationID; got != goldenActorConversation {
		t.Fatalf("developer conversation %q", got)
	}
}

func TestAgentWithoutASessionHasNoConversation(t *testing.T) {
	herdr := Herdr{Agents: []LiveAgent{live("claude", "", "w1:p1", "w1:t1", "/work/x"), live("codex", "stranger", "w1:p2", "w1:t2", "/work/x")}}
	agents := Merge(nil, herdr, nil, underWork)
	if a := byActor(t, agents, ""); a.ConversationID != "" {
		t.Fatalf("agent without session conversation %q", a.ConversationID)
	}
	if a := byActor(t, agents, "codex:stranger"); a.ConversationID != actorConversationID("codex:stranger") {
		t.Fatalf("unregistered agent with a session conversation %q", a.ConversationID)
	}
}
