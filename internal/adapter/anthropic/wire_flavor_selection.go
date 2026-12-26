package anthropic

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
)

// interactiveFlavorSlugPrefix is the slug prefix of the claude-cli
// interactive caller flavor.
const interactiveFlavorSlugPrefix = "claude-code-interactive"

type wireFlavorSelectionError struct {
	sentinel error
	message  string
}

func (e wireFlavorSelectionError) Error() string {
	return e.message
}

func (e wireFlavorSelectionError) Unwrap() error {
	return e.sentinel
}

func newWireFlavorSelectionError(sentinel error, message string) error {
	return wireFlavorSelectionError{
		sentinel: sentinel,
		message:  message,
	}
}

const (
	requestClassMain       = "main"
	requestClassSubagent   = "subagent"
	requestClassAuxiliary  = "auxiliary"
	requestClassCompaction = "compaction"
)

type firstPartyRequestClass string

const (
	firstPartyClassMain             firstPartyRequestClass = requestClassMain
	firstPartyClassSubagent         firstPartyRequestClass = requestClassSubagent
	firstPartyClassAuxiliary        firstPartyRequestClass = requestClassAuxiliary
	firstPartyClassCompaction       firstPartyRequestClass = requestClassCompaction
	firstPartyClassBlockingSubagent firstPartyRequestClass = "blocking-subagent"
)

func normalizeFirstPartyRequestClass(raw string) string {
	normalized := firstPartyRequestClass(strings.ToLower(strings.TrimSpace(raw)))
	switch normalized {
	case firstPartyClassMain,
		firstPartyClassSubagent,
		firstPartyClassAuxiliary,
		firstPartyClassCompaction:
		return string(normalized)
	case firstPartyClassBlockingSubagent:
		return requestClassSubagent
	default:
		return ""
	}
}

func featureVectorForRequest(req Request) WireFlavorFeatureVector {
	vector := req.FeatureVector
	if strings.TrimSpace(vector.ModelID) == "" {
		vector.ModelID = strings.TrimSpace(req.Model)
	}

	if !vector.HasTools {
		vector.HasTools = len(req.Tools) > 0
	}

	if !vector.HasThinking {
		vector.HasThinking = req.Thinking != nil && req.Thinking.Type != "disabled"
	}

	if !vector.HasStructuredOutput {
		vector.HasStructuredOutput = req.OutputConfig != nil && len(req.OutputConfig.Format) > 0
	}

	if !vector.IsThreadContinuation {
		vector.IsThreadContinuation = req.Thread != nil &&
			strings.TrimSpace(req.Thread.PreviousMessageID) != ""
	}

	if strings.TrimSpace(vector.RequestClass) == "" {
		vector.RequestClass = requestClassFromRequest(req, vector.IsSubagent)
	}

	if !vector.IsSubagent {
		vector.IsSubagent = strings.EqualFold(
			strings.TrimSpace(vector.RequestClass),
			requestClassSubagent,
		)
	}

	return vector
}

func requestClassFromRequest(req Request, isSubagent bool) string {
	if req.RequestHeaders != nil {
		if rc := strings.ToLower(strings.TrimSpace(req.RequestHeaders.RequestClass)); rc != "" {
			return rc
		}

		if strings.TrimSpace(req.RequestHeaders.Compaction) != "" {
			return requestClassCompaction
		}

		firstParty := normalizeFirstPartyRequestClass(req.RequestHeaders.FirstPartyRequestClass)
		if firstParty != "" {
			return firstParty
		}
	}

	if isSubagent {
		return requestClassSubagent
	}

	if req.Thread != nil {
		threadType := strings.ToLower(strings.TrimSpace(req.Thread.Type))
		if threadType == requestClassMain || threadType == requestClassSubagent {
			return threadType
		}
	}

	return requestClassMain
}

const (
	flavorStepConfiguredProfile = 0
	flavorStepExactModel        = 1
	flavorStepSameLine          = 2
	flavorStepAnyInteractive    = 3
)

type flavorSelection struct {
	flavor      WireFlavor
	slug        string
	sourceModel string
	score       int
	step        int
}

func (selection *flavorSelection) consider(
	slug string,
	flavor WireFlavor,
	sourceModel string,
	score int,
) {
	if selection.slug != "" && !flavorBeats(slug, flavor, score, selection) {
		return
	}

	*selection = flavorSelection{
		flavor:      flavor,
		slug:        slug,
		sourceModel: sourceModel,
		score:       score,
		step:        flavorStepConfiguredProfile,
	}
}

func flavorBeats(
	slug string,
	flavor WireFlavor,
	score int,
	current *flavorSelection,
) bool {
	if cmp := compareSemver(flavorCLIVersion(flavor), flavorCLIVersion(current.flavor)); cmp != 0 {
		return cmp > 0
	}

	if score != current.score {
		return score > current.score
	}

	if flavor.RecordCount != current.flavor.RecordCount {
		return flavor.RecordCount > current.flavor.RecordCount
	}

	return slug < current.slug
}

func flavorCLIVersion(flavor WireFlavor) string {
	if version := strings.TrimSpace(flavor.CLIVersion); version != "" {
		return version
	}

	return VersionFromUserAgent(flavor.UserAgent)
}

type parsedSemver struct {
	major int
	minor int
	patch int
	valid bool
}

func parseSemver(raw string) parsedSemver {
	invalid := parsedSemver{major: 0, minor: 0, patch: 0, valid: false}

	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if trimmed == "" {
		return invalid
	}

	if cut := strings.IndexAny(trimmed, "-+"); cut >= 0 {
		trimmed = trimmed[:cut]
	}

	parts := strings.Split(trimmed, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return invalid
	}

	var nums [3]int

	for index, part := range parts {
		value, err := strconv.Atoi(part)
		if err != nil || value < 0 {
			return invalid
		}

		nums[index] = value
	}

	return parsedSemver{
		major: nums[0],
		minor: nums[1],
		patch: nums[2],
		valid: true,
	}
}

func compareSemver(left, right string) int {
	leftSemver := parseSemver(left)
	rightSemver := parseSemver(right)
	if leftSemver.valid != rightSemver.valid {
		if leftSemver.valid {
			return 1
		}

		return -1
	}

	if !leftSemver.valid {
		return 0
	}

	if leftSemver.major != rightSemver.major {
		if leftSemver.major > rightSemver.major {
			return 1
		}

		return -1
	}

	if leftSemver.minor != rightSemver.minor {
		if leftSemver.minor > rightSemver.minor {
			return 1
		}

		return -1
	}

	if leftSemver.patch != rightSemver.patch {
		if leftSemver.patch > rightSemver.patch {
			return 1
		}

		return -1
	}

	return 0
}

func featureVectorMatchScore(learned, request WireFlavorFeatureVector) int {
	score := 0
	if strings.EqualFold(
		strings.TrimSpace(learned.RequestClass),
		strings.TrimSpace(request.RequestClass),
	) {
		score++
	}

	if learned.IsThreadContinuation == request.IsThreadContinuation {
		score++
	}

	if learned.HasTools == request.HasTools {
		score++
	}

	if learned.HasThinking == request.HasThinking {
		score++
	}

	if learned.HasStructuredOutput == request.HasStructuredOutput {
		score++
	}

	if learned.IsSubagent == request.IsSubagent {
		score++
	}

	return score
}

func (selection *flavorSelection) logBorrowed(ctx context.Context, requestedModel string) {
	if selection.step < flavorStepSameLine {
		return
	}

	slog.InfoContext(
		ctx,
		"anthropic.wire_flavor.borrowed",
		"concern",
		wireBaselineConcern,
		"subcomponent",
		"anthropic",
		"model",
		requestedModel,
		"source_model",
		selection.sourceModel,
		"slug",
		selection.slug,
		"step",
		selection.step,
	)
}

// selectInteractiveFlavor chooses an explicitly configured learned profile
// when present. Otherwise it considers only interactive slugs, in order: a
// flavor learned for the requested model, a flavor learned for another model
// in the same line, and then any interactive flavor. Within a step it ranks
// candidates by newest parsed CLI semver, highest feature-vector match score,
// highest observed record count, and lexicographically smallest slug.
func selectInteractiveFlavor(
	flavors map[string]WireFlavor,
	featureVector WireFlavorFeatureVector,
	modelLines map[string]string,
) (flavorSelection, error) {
	var zero flavorSelection
	wireProfile := strings.TrimSpace(featureVector.WireProfile)
	if wireProfile != "" {
		flavor, ok := flavors[wireProfile]
		if !ok {
			return zero, missingWireProfileError(wireProfile)
		}

		return flavorSelection{
			flavor:      flavor,
			slug:        wireProfile,
			sourceModel: "",
			score:       0,
			step:        flavorStepConfiguredProfile,
		}, nil
	}

	model := strings.TrimSpace(featureVector.ModelID)
	if model == "" {
		return zero, newWireFlavorSelectionError(
			ErrBaselineInvalid,
			"anthropic wire baseline invalid: request feature vector has empty model id",
		)
	}

	requestedLine := modelLines[model]
	var candidates [flavorStepAnyInteractive + 1]flavorSelection

	for slug, flavor := range flavors {
		if !strings.HasPrefix(slug, interactiveFlavorSlugPrefix) {
			continue
		}

		firstModel := ""
		bestScore := -1

		for _, learned := range flavor.FeatureVectors {
			learnedModel := strings.TrimSpace(learned.ModelID)
			if firstModel == "" {
				firstModel = learnedModel
			}

			score := featureVectorMatchScore(learned, featureVector)
			if score > bestScore {
				bestScore = score
			}

			switch {
			case featureVectorsMatch(learned, featureVector):
				candidates[flavorStepExactModel].consider(slug, flavor, learnedModel, score)
			case requestedLine != "" && modelLines[learnedModel] == requestedLine:
				candidates[flavorStepSameLine].consider(slug, flavor, learnedModel, score)
			}
		}

		if bestScore < 0 {
			var emptyVector WireFlavorFeatureVector
			bestScore = featureVectorMatchScore(emptyVector, featureVector)
		}

		candidates[flavorStepAnyInteractive].consider(slug, flavor, firstModel, bestScore)
	}

	for step := flavorStepExactModel; step <= flavorStepAnyInteractive; step++ {
		if candidates[step].slug != "" {
			selection := candidates[step]
			selection.step = step

			return selection, nil
		}
	}

	return zero, newWireFlavorSelectionError(
		ErrBaselineInvalid,
		"anthropic wire baseline invalid: no claude-code-interactive flavor in baseline",
	)
}

func featureVectorsMatch(learned WireFlavorFeatureVector, request WireFlavorFeatureVector) bool {
	return strings.TrimSpace(learned.ModelID) == strings.TrimSpace(request.ModelID)
}

func missingWireProfileError(wireProfile string) error {
	message := fmt.Sprintf(
		"anthropic wire flavor unseeded: configured wire profile %q has no learned claude-cli baseline",
		wireProfile,
	)

	return newWireFlavorSelectionError(ErrFlavorUnseeded, message)
}
