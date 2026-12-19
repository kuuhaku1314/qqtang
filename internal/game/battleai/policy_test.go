package battleai

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"qqtang/internal/game/battleengine"
	"qqtang/internal/game/battleenv"
)

type fixedRunner struct {
	logits                []float32
	expectedSpatialLength int
}

type recurrentTestRunner struct{}

func (recurrentTestRunner) RunActor(_ []float32, _ []float32, _ []uint8) ([]float32, error) {
	return nil, fmt.Errorf("stateless inference was used for a recurrent actor")
}

func (recurrentTestRunner) RunActorRecurrent(
	_ []float32,
	_ []float32,
	_ []uint8,
	memory []float32,
	reset bool,
) ([]float32, []float32, error) {
	value := float32(0)
	if !reset && len(memory) != 0 {
		value = memory[0]
	}
	logits := make([]float32, battleengine.DiscreteActionCount)
	if value == 0 {
		logits[battleengine.ActionMoveRight] = 10
	} else {
		logits[battleengine.ActionMoveLeft] = 10
	}
	next := make([]float32, len(memory))
	if len(next) != 0 {
		next[0] = value + 1
	}
	return logits, next, nil
}

func (runner fixedRunner) RunActor(spatial []float32, _ []float32, _ []uint8) ([]float32, error) {
	if runner.expectedSpatialLength != 0 && len(spatial) != runner.expectedSpatialLength {
		return nil, fmt.Errorf("spatial size = %d, want %d", len(spatial), runner.expectedSpatialLength)
	}
	return append([]float32(nil), runner.logits...), nil
}

func candidateFixture(t *testing.T) (*battleengine.Engine, battleengine.Observation, []battleengine.Action) {
	t.Helper()
	grid := battleengine.Grid{Width: 5, Height: 3, Cells: make([]battleengine.Tile, 15)}
	for index := range grid.Cells {
		grid.Cells[index].FlamePassable = true
	}
	engine, err := battleengine.New(battleengine.Config{
		Seed: 1,
		Grid: grid,
		Rules: battleengine.Rules{
			TickMS: 20, RoundDurationMS: 240_000, BombFuseMS: 3_000,
			FlameDurationMS: 600, TrapDurationMS: 6_000, ActorHalfSizePixels: 10,
		},
		Participants: []battleengine.Participant{
			{PlayerID: 1, TeamID: 1, Source: battleengine.ParticipantVirtualAI, Spawn: battleengine.Cell{Row: 1, Col: 1}, SpeedPixelsPerSecond: 80, BombCapacity: 1, BombPower: 1},
			{PlayerID: 2, TeamID: 2, Source: battleengine.ParticipantHuman, Spawn: battleengine.Cell{Row: 1, Col: 3}, SpeedPixelsPerSecond: 80, BombCapacity: 1, BombPower: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	observation, err := engine.Observation(1)
	if err != nil {
		t.Fatal(err)
	}
	legal, err := engine.LegalActions(1)
	if err != nil {
		t.Fatal(err)
	}
	return engine, observation, legal
}

func TestNeuralCandidatesUsesStableLegalActionIDs(t *testing.T) {
	engine, observation, legal := candidateFixture(t)
	logits := make([]float32, battleengine.DiscreteActionCount)
	logits[battleengine.ActionMoveRight] = 10
	policy := NeuralCandidates{
		Contract: Contract{
			Format: ONNXActorFormat, ContractVersion: 1, ModelArchitectureVersion: 2,
			TensorVersion: battleenv.TensorSchemaVersion,
			Channels:      battleenv.SpatialChannels, Scalars: battleenv.ScalarFeatures,
			Actions: int(battleengine.DiscreteActionCount), Height: 13, Width: 15,
			ONNXSHA256: "0000000000000000000000000000000000000000000000000000000000000000",
		},
		Runner: fixedRunner{logits: logits},
	}
	candidates, err := policy.CandidateActionsWithSnapshot(engine.Clone(), observation, legal, 2)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := candidates[0].Action.ID()
	if !ok || id != battleengine.ActionMoveRight {
		t.Fatalf("top candidate ID = %d/%t, want move right", id, ok)
	}
	// Existing schema-16 releases receive exactly their original 91 planes;
	// the newly appended public terrain does not change their ONNX input shape.
	policy.Contract.Channels = battleenv.LegacySpatialChannels
	policy.Runner = fixedRunner{logits: logits, expectedSpatialLength: battleenv.LegacySpatialChannels * 13 * 15}
	if _, err := policy.CandidateActionsWithSnapshot(engine.Clone(), observation, legal, 2); err != nil {
		t.Fatal(err)
	}
}

type malformedRunner struct {
	recurrentTestRunner
	fault string
}

func (r malformedRunner) RunActorRecurrent(_ []float32, _ []float32, _ []uint8, memory []float32, _ bool) ([]float32, []float32, error) {
	output := make([]float32, battleengine.DiscreteActionCount)
	next := slices.Clone(memory)
	next[0]++
	switch r.fault {
	case "length":
		output = output[:1]
	case "logit":
		output[0] = float32(math.NaN())
	case "memory":
		next[0] = float32(math.Inf(1))
	}
	return output, next, nil
}

func TestCandidateFailureDoesNotCommitRecurrentState(t *testing.T) {
	engine, obs, legal := candidateFixture(t)
	for _, fault := range []string{"length", "logit", "memory"} {
		t.Run(fault, func(t *testing.T) {
			p := &NeuralCandidates{Contract: Contract{Format: ONNXActorFormat, ContractVersion: 2,
				Channels: battleenv.SpatialChannels, Scalars: battleenv.ScalarFeatures,
				Actions: int(battleengine.DiscreteActionCount), Height: 13, Width: 15,
				RecurrentHiddenSize: 1}, Runner: malformedRunner{fault: fault},
				memory: []float32{7}, refuge: []bool{true}}
			if _, err := p.CandidateActionsWithSnapshot(engine, obs, legal, 1); err == nil {
				t.Error("invalid output accepted")
			}
			if p.memory[0] != 7 || len(p.refuge) != 1 || !p.refuge[0] {
				t.Fatalf("invalid response changed actor state: memory=%v refuge=%v", p.memory, p.refuge)
			}
		})
	}
}

func TestActorPolicyFactoryIsolatesRecurrentMemoryPerVirtualActor(t *testing.T) {
	grid := battleengine.Grid{Width: 5, Height: 3, Cells: make([]battleengine.Tile, 15)}
	for index := range grid.Cells {
		grid.Cells[index].FlamePassable = true
	}
	engine, err := battleengine.New(battleengine.Config{
		Seed: 2,
		Grid: grid,
		Rules: battleengine.Rules{
			TickMS: 20, RoundDurationMS: 240_000, BombFuseMS: 3_000,
			FlameDurationMS: 600, TrapDurationMS: 6_000, ActorHalfSizePixels: 10,
		},
		Participants: []battleengine.Participant{
			{PlayerID: 1, TeamID: 1, Source: battleengine.ParticipantVirtualAI, Spawn: battleengine.Cell{Row: 1, Col: 1}, SpeedPixelsPerSecond: 80, BombCapacity: 1, BombPower: 1},
			{PlayerID: 2, TeamID: 2, Source: battleengine.ParticipantHuman, Spawn: battleengine.Cell{Row: 1, Col: 3}, SpeedPixelsPerSecond: 80, BombCapacity: 1, BombPower: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	observation, err := engine.Observation(1)
	if err != nil {
		t.Fatal(err)
	}
	legal, err := engine.LegalActions(1)
	if err != nil {
		t.Fatal(err)
	}
	contract := Contract{
		Format: ONNXActorFormat, ContractVersion: 2, ModelArchitectureVersion: 2,
		TensorVersion: battleenv.TensorSchemaVersion,
		Channels:      battleenv.SpatialChannels, Scalars: battleenv.ScalarFeatures,
		Actions: int(battleengine.DiscreteActionCount), Height: 13, Width: 15,
		RecurrentHiddenSize: 4,
	}
	templatePolicy, err := buildActorPolicy(contract, recurrentTestRunner{}, ActorPolicyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	factory, ok := templatePolicy.(interface {
		NewActorPolicy() battleengine.Policy
	})
	if !ok {
		t.Fatalf("deployment policy %T does not create actor-local policies", templatePolicy)
	}
	left := factory.NewActorPolicy().(battleengine.SnapshotPolicy)
	right := factory.NewActorPolicy().(battleengine.SnapshotPolicy)
	choose := func(policy battleengine.SnapshotPolicy) battleengine.ActionID {
		action, chooseErr := policy.ChooseActionWithSnapshot(engine.Clone(), observation, legal)
		if chooseErr != nil {
			t.Fatal(chooseErr)
		}
		id, valid := action.ID()
		if !valid {
			t.Fatalf("policy returned action without an ID: %+v", action)
		}
		return id
	}
	if got := choose(left); got != battleengine.ActionMoveRight {
		t.Fatalf("left first decision = %d, want right", got)
	}
	if got := choose(left); got != battleengine.ActionMoveLeft {
		t.Fatalf("left remembered decision = %d, want left", got)
	}
	if got := choose(right); got != battleengine.ActionMoveRight {
		t.Fatalf("right inherited left memory: decision = %d", got)
	}
}

func TestSeededActorPolicySamplesOnlyWhenTheContractEnablesIt(t *testing.T) {
	contract := Contract{
		Format: ONNXActorFormat, ContractVersion: 2, ModelArchitectureVersion: 2,
		TensorVersion: battleenv.TensorSchemaVersion,
		Channels:      battleenv.SpatialChannels, Scalars: battleenv.ScalarFeatures,
		Actions: int(battleengine.DiscreteActionCount), Height: 13, Width: 15,
		RecurrentHiddenSize: 4,
	}
	type seeded interface {
		NewSeededActorPolicy(seed uint64) battleengine.Policy
	}
	isGreedy := func(policy battleengine.Policy) bool {
		_, ok := policy.(battleengine.GreedyCandidatePolicy)
		return ok
	}
	for _, sampling := range []*SamplingConfig{nil, {Enabled: false, MinP: 0.02}} {
		contract.Sampling = sampling
		greedy, err := buildActorPolicy(contract, recurrentTestRunner{}, ActorPolicyConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if policy := greedy.(seeded).NewSeededActorPolicy(1); !isGreedy(policy) {
			t.Fatalf("sampling %+v must stay greedy, got %T", sampling, policy)
		}
	}
	contract.Sampling = &SamplingConfig{Enabled: true, MinP: 0.02, Temperature: 1}
	for _, invalid := range []SamplingConfig{
		{Enabled: true, MinP: math.NaN()}, {Enabled: true, MinP: .1, Temperature: math.NaN()},
		{Enabled: true, MinP: .1, Temperature: math.Inf(1)},
	} {
		bad := contract
		bad.Sampling = &invalid
		if bad.Validate() == nil {
			t.Fatalf("invalid sampling accepted %+v", invalid)
		}
	}
	sampled, err := buildActorPolicy(contract, recurrentTestRunner{}, ActorPolicyConfig{})
	if err != nil {
		t.Fatal(err)
	}
	policy, ok := sampled.(seeded).NewSeededActorPolicy(1).(SampledCandidatePolicy)
	if !ok || policy.MinP != 0.02 || policy.Temperature != 1 || policy.Rand == nil {
		t.Fatalf("sampled deployment policy = %+v", policy)
	}
	searched, err := buildActorPolicy(contract, recurrentTestRunner{}, ActorPolicyConfig{EnableSearch: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := searched.(seeded).NewSeededActorPolicy(1).(battleengine.TopKSearchPolicy); !ok {
		t.Fatal("an enabled search must take precedence over sampling")
	}
	for _, sampling := range []SamplingConfig{{Enabled: true}, {Enabled: true, MinP: 1.5}, {Enabled: true, MinP: 0.02, Temperature: -1}} {
		contract.Sampling = &sampling
		if err := contract.Validate(); err == nil {
			t.Fatalf("sampling %+v must be rejected", sampling)
		}
	}
}
