package battleengine

import "testing"

func TestEliminatedVirtualActorDoesNotConsumePolicyState(t *testing.T) {
	c := testConfig()
	c.Participants = append(c.Participants, Participant{PlayerID: 3, TeamID: 2, Source: ParticipantVirtualAI, Spawn: Cell{Row: 2, Col: 2}, SpeedPixelsPerSecond: 80, BombCapacity: 1, BombPower: 1})
	engine := mustEngine(t, c)
	engine.actors[engine.actorIndex(3)].State = ActorEliminated
	calls := 0
	runtime, err := NewRuntime(engine, map[uint16]Policy{3: PolicyFunc(func(o Observation, legal []Action) (Action, error) { calls++; return Action{PlayerID: 3}, nil })})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runtime.StepWithTraceConcurrentPolicies(nil)
	if err != nil || calls != 0 || len(result.Actions) != 1 || result.Actions[0] != (Action{PlayerID: 3}) {
		t.Fatalf("calls=%d result=%+v err=%v", calls, result.Actions, err)
	}
}

func TestPolicySnapshotCannotPredictRecycledDispatch(t *testing.T) {
	c := testConfig()
	c.Rules.RoundDurationMS = 60000
	e := mustEngine(t, c)
	e.elapsedMS = nativePickupDispatchIntervalMS
	e.recycledPickupSceneIDs = []uint32{SceneBombPowerSmall}
	view, err := e.PolicySnapshot(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = view.Step(nil); err != nil {
		t.Fatal(err)
	}
	if len(view.pendingPickupDispatches) > 0 || len(view.recycledPickupSceneIDs) > 0 {
		t.Error("policy snapshot regenerated a hidden bird dispatch")
	}
	// A new hypothetical destruction inside a search must not reactivate it.
	view.recycledPickupSceneIDs = []uint32{SceneSpeedSmall}
	if len(view.dispatchRecycledPickups()) != 0 || len(view.pendingPickupDispatches) != 0 {
		t.Fatal("branch predicted random drop")
	}
	if len(e.recycledPickupSceneIDs) != 1 {
		t.Fatal("authoritative queue lost")
	}
	if _, err = e.Step(nil); err != nil {
		t.Fatal(err)
	}
	if len(e.pendingPickupDispatches) != 1 {
		t.Fatal("expected real queued dispatch")
	}
}

// A transformation landing next tick would save the trapped placer. Until
// it is visible, the placement guard must make the same decision without it.
func TestPlacementGuardIgnoresPendingTransformation(t *testing.T) {
	config := testConfig()
	config.Participants[1].Source = ParticipantVirtualAI
	for _, cell := range []Cell{{Row: 0, Col: 3}, {Row: 1, Col: 2}, {Row: 1, Col: 4}, {Row: 2, Col: 3}} {
		index := int(cell.Row)*int(config.Grid.Width) + int(cell.Col)
		config.Grid.Cells[index] = Tile{Kind: CellSolid}
	}
	engine := mustEngine(t, config)
	runtime := &Runtime{engine: engine}
	plan := []Action{{PlayerID: 2, PlaceBomb: true}}
	if runtime.virtualActorSurvivesJointPlan(plan, 2) {
		t.Fatal("enclosed placer unexpectedly survived without protection")
	}
	cover := Pickup{SceneID: 101, Cell: config.Participants[1].Spawn, State: PickupAvailable}
	engine.pendingPickupDispatches = []pendingPickupDispatch{{Pickup: cover, ActivateAtMS: config.Rules.TickMS}}
	if runtime.virtualActorSurvivesJointPlan(plan, 2) {
		t.Fatal("placement guard counted a future transformation")
	}
	if len(engine.pendingPickupDispatches) != 1 {
		t.Fatal("projection changed the live dispatch queue")
	}
	engine.pendingPickupDispatches = nil
	engine.installAuthoritativePickup(cover)
	if !runtime.virtualActorSurvivesJointPlan(plan, 2) {
		t.Fatal("placement guard ignored visible protection")
	}
}
