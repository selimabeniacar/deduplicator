package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"

	"gopkg.in/yaml.v3"
)

func init() {
	log.SetFlags(0)
	log.SetPrefix("[dedup] ")
}

// --- YAML Structs ---

type Scenario struct {
	ID         int    `yaml:"id,omitempty"`
	Definition string `yaml:"definition"`
}

type DefinitionsFile struct {
	Scenarios []Scenario `yaml:"scenarios"`
}

type ComparisonEntry struct {
	ID         int    `yaml:"id"`
	Definition string `yaml:"definition"`
	Duplicate  *bool  `yaml:"duplicate"`
	Reason     string `yaml:"reason"`
}

type ChunkTemplate struct {
	NewScenario Scenario          `yaml:"new_scenario"`
	Comparisons []ComparisonEntry `yaml:"comparisons"`
}

type StateScenario struct {
	ID          int    `yaml:"id"`
	Definition  string `yaml:"definition"`
	IsDuplicate bool   `yaml:"is_duplicate"`
}

type StateResult struct {
	ID             int      `yaml:"id"`
	Definition     string   `yaml:"definition"`
	DuplicateCount int      `yaml:"duplicate_count"`
	RemainingRuns  int      `yaml:"remaining_runs"`
	TotalRuns      int      `yaml:"total_runs"`
	Reasons        []string `yaml:"reasons"`
}

type StateFile struct {
	NewScenario StateScenario `yaml:"new_scenario"`
	Results     []StateResult `yaml:"results"`
}

const stateFileName = ".dedup-state.yaml"

// --- Prompt Template ---

const geminiPromptTemplate = `Edit the file %s in place.
It contains a YAML structure with a new_scenario and a list of comparisons.
For each entry in comparisons, determine if the new_scenario is semantically a duplicate.
Two BDD scenarios are duplicates if they describe the same behavior/intent, even if worded differently.
Focus on the Given/When/Then semantics, not exact wording.

Rules:
- ONLY fill in the "duplicate" field (true or false) and the "reason" field (brief explanation)
- Do NOT modify any other fields or the YAML structure
- Write the result back to the same file

Example of a filled entry:
  - id: 1
    definition: "Given a user is logged in When they click logout Then they are redirected"
    duplicate: true
    reason: "Same logout flow described with different wording"`

// --- Helper Functions ---

func chunkScenarios(scenarios []Scenario, size int) [][]Scenario {
	var chunks [][]Scenario
	for i := 0; i < len(scenarios); i += size {
		end := i + size
		if end > len(scenarios) {
			end = len(scenarios)
		}
		chunks = append(chunks, scenarios[i:end])
	}
	return chunks
}

func buildChunkTemplate(newScenario Scenario, chunk []Scenario) ([]byte, error) {
	tmpl := ChunkTemplate{
		NewScenario: newScenario,
	}
	for _, s := range chunk {
		tmpl.Comparisons = append(tmpl.Comparisons, ComparisonEntry{
			ID:         s.ID,
			Definition: s.Definition,
		})
	}
	return yaml.Marshal(tmpl)
}

func invokeGemini(chunkPath string) error {
	prompt := fmt.Sprintf(geminiPromptTemplate, chunkPath)
	cmd := exec.Command("gemini", "-p", prompt)
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gemini command failed: %w", err)
	}
	return nil
}

func readChunkResult(path string) (*ChunkTemplate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read chunk file: %w", err)
	}
	var result ChunkTemplate
	if err := yaml.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("failed to parse chunk file: %w", err)
	}
	return &result, nil
}

func writeChunkFile(templateBytes []byte) (string, error) {
	tmpFile, err := os.CreateTemp("", "dedup-chunk-*.yaml")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	if _, err := tmpFile.Write(templateBytes); err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("failed to write temp file: %w", err)
	}
	tmpFile.Close()
	return tmpFile.Name(), nil
}

func maxID(scenarios []Scenario) int {
	max := 0
	for _, s := range scenarios {
		if s.ID > max {
			max = s.ID
		}
	}
	return max
}

func loadOrInitState(path string, newScenario Scenario, definitions []Scenario, totalRuns int) (*StateFile, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		var state StateFile
		if err := yaml.Unmarshal(data, &state); err == nil {
			if state.NewScenario.Definition == newScenario.Definition {
				log.Printf("Resuming from existing state (remaining_runs=%d)", state.Results[0].RemainingRuns)
				return &state, nil
			}
			log.Printf("State file has different scenario definition, starting fresh")
		} else {
			log.Printf("Failed to parse existing state file, starting fresh: %v", err)
		}
	}

	state := &StateFile{
		NewScenario: StateScenario{
			ID:          newScenario.ID,
			Definition:  newScenario.Definition,
			IsDuplicate: false,
		},
	}
	for _, s := range definitions {
		state.Results = append(state.Results, StateResult{
			ID:             s.ID,
			Definition:     s.Definition,
			DuplicateCount: 0,
			RemainingRuns:  totalRuns,
			TotalRuns:      totalRuns,
			Reasons:        []string{},
		})
	}
	return state, nil
}

func writeState(path string, state *StateFile) error {
	data, err := yaml.Marshal(state)
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}
	return os.WriteFile(path, data, 0644)
}

// --- Main ---

func main() {
	definitionsPath := flag.String("definitions", "", "Path to definitions.yaml (existing scenario pool)")
	newScenarioPath := flag.String("new-scenario", "", "Path to new_scenario.yaml (scenario to check)")
	runs := flag.Int("runs", 1, "Number of comparison runs")
	threshold := flag.Float64("threshold", 0.8, "Fraction required to declare duplicate")
	flag.Parse()

	if *definitionsPath == "" || *newScenarioPath == "" {
		fmt.Fprintln(os.Stderr, "Error: --definitions and --new-scenario are required")
		flag.Usage()
		os.Exit(2)
	}

	statePath := stateFileName

	// Load definitions
	log.Printf("Loading definitions from %s", *definitionsPath)
	defData, err := os.ReadFile(*definitionsPath)
	if err != nil {
		log.Fatalf("Error reading definitions file: %v", err)
	}
	var defs DefinitionsFile
	if err := yaml.Unmarshal(defData, &defs); err != nil {
		log.Fatalf("Error parsing definitions file: %v", err)
	}
	log.Printf("Loaded %d existing scenarios", len(defs.Scenarios))

	// Load new scenario
	log.Printf("Loading new scenario from %s", *newScenarioPath)
	nsData, err := os.ReadFile(*newScenarioPath)
	if err != nil {
		log.Fatalf("Error reading new scenario file: %v", err)
	}
	var newScenario Scenario
	if err := yaml.Unmarshal(nsData, &newScenario); err != nil {
		log.Fatalf("Error parsing new scenario file: %v", err)
	}

	// Assign ID as max existing + 1
	newScenario.ID = maxID(defs.Scenarios) + 1
	log.Printf("Assigned new scenario ID: %d", newScenario.ID)

	// Load or initialize state
	log.Printf("Checking for existing state in %s", statePath)
	state, err := loadOrInitState(statePath, newScenario, defs.Scenarios, *runs)
	if err != nil {
		log.Fatalf("Error loading state: %v", err)
	}

	// Build lookup for state results by ID
	resultIndex := make(map[int]int)
	for i, r := range state.Results {
		resultIndex[r.ID] = i
	}

	// Determine how many runs remain
	runsToExecute := 0
	if len(state.Results) > 0 {
		runsToExecute = state.Results[0].RemainingRuns
	}

	if runsToExecute == 0 {
		log.Printf("No runs remaining, using existing results")
	} else {
		log.Printf("Will execute %d run(s) with threshold %.0f%%", runsToExecute, *threshold*100)
	}

	// Execute runs
	chunks := chunkScenarios(defs.Scenarios, 20)

	for run := 1; run <= runsToExecute; run++ {
		log.Printf("Starting run %d/%d", run, runsToExecute)

		for chunkIdx, chunk := range chunks {
			log.Printf("  Chunk %d/%d (%d scenarios)", chunkIdx+1, len(chunks), len(chunk))

			templateBytes, err := buildChunkTemplate(newScenario, chunk)
			if err != nil {
				log.Printf("  Chunk %d: failed to build template: %v", chunkIdx+1, err)
				continue
			}

			// Write chunk to temp file
			chunkPath, err := writeChunkFile(templateBytes)
			if err != nil {
				log.Printf("  Chunk %d: %v", chunkIdx+1, err)
				continue
			}

			// Invoke gemini to edit file in place (with retry)
			log.Printf("  Chunk %d: invoking gemini on %s", chunkIdx+1, chunkPath)
			var invokeErr error
			for attempt := 0; attempt < 2; attempt++ {
				if attempt > 0 {
					os.WriteFile(chunkPath, templateBytes, 0644)
					log.Printf("  Chunk %d: retrying gemini call...", chunkIdx+1)
				}
				invokeErr = invokeGemini(chunkPath)
				if invokeErr == nil {
					break
				}
				log.Printf("  Chunk %d: gemini failed (attempt %d): %v", chunkIdx+1, attempt+1, invokeErr)
			}
			if invokeErr != nil {
				os.Remove(chunkPath)
				log.Printf("  Chunk %d: skipping after retry failure", chunkIdx+1)
				continue
			}

			// Read back the edited file
			log.Printf("  Chunk %d: reading gemini result", chunkIdx+1)
			parsed, parseErr := readChunkResult(chunkPath)
			os.Remove(chunkPath)
			if parseErr != nil {
				log.Printf("  Chunk %d: failed to read result: %v, skipping", chunkIdx+1, parseErr)
				continue
			}

			// Accumulate results
			for _, comp := range parsed.Comparisons {
				idx, ok := resultIndex[comp.ID]
				if !ok {
					continue
				}
				if comp.Duplicate != nil && *comp.Duplicate {
					state.Results[idx].DuplicateCount++
					reason := strings.TrimSpace(comp.Reason)
					if reason != "" {
						state.Results[idx].Reasons = append(state.Results[idx].Reasons, reason)
					}
					log.Printf("  Scenario %d flagged as duplicate: %s", comp.ID, reason)
				}
			}
		}

		// Decrement remaining runs for all entries
		for i := range state.Results {
			state.Results[i].RemainingRuns--
		}

		// Checkpoint
		log.Printf("Run %d complete, saving checkpoint (%d remaining)", run, state.Results[0].RemainingRuns)
		if err := writeState(statePath, state); err != nil {
			log.Printf("Warning: failed to write state checkpoint: %v", err)
		}
	}

	// Compute final verdict
	log.Printf("Computing final verdict...")
	isDuplicate := false
	for _, r := range state.Results {
		if r.TotalRuns > 0 {
			ratio := float64(r.DuplicateCount) / float64(r.TotalRuns)
			log.Printf("  Scenario %d: %d/%d runs flagged duplicate (%.0f%%)", r.ID, r.DuplicateCount, r.TotalRuns, ratio*100)
			if ratio >= *threshold {
				isDuplicate = true
			}
		}
	}

	state.NewScenario.IsDuplicate = isDuplicate
	if err := writeState(statePath, state); err != nil {
		log.Fatalf("Error writing final state: %v", err)
	}
	log.Printf("State written to %s", statePath)

	if isDuplicate {
		log.Fatalf("New scenario is a duplicate of an existing scenario")
	}
	log.Printf("New scenario is not a duplicate")
}
