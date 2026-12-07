package anthropic

import (
	"context"
	"fmt"
	"log/slog"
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

func featureVectorForRequest(req Request) WireFlavorFeatureVector {
	if strings.TrimSpace(req.FeatureVector.ModelID) != "" {
		return req.FeatureVector
	}

	return WireFlavorFeatureVector{
		ModelID:     strings.TrimSpace(req.Model),
		WireProfile: "",
	}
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
	step        int
}

func (selection *flavorSelection) consider(slug string, flavor WireFlavor, sourceModel string) {
	if selection.slug != "" && slug >= selection.slug {
		return
	}

	*selection = flavorSelection{
		flavor:      flavor,
		slug:        slug,
		sourceModel: sourceModel,
		step:        flavorStepConfiguredProfile,
	}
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
// in the same line, and then any interactive flavor. Within a step it uses
// the lexicographically smallest slug.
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

		for _, learned := range flavor.FeatureVectors {
			learnedModel := strings.TrimSpace(learned.ModelID)
			if firstModel == "" {
				firstModel = learnedModel
			}

			switch {
			case featureVectorsMatch(learned, featureVector):
				candidates[flavorStepExactModel].consider(slug, flavor, learnedModel)
			case requestedLine != "" && modelLines[learnedModel] == requestedLine:
				candidates[flavorStepSameLine].consider(slug, flavor, learnedModel)
			}
		}

		candidates[flavorStepAnyInteractive].consider(slug, flavor, firstModel)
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
	// Match on model only. The per-model learned flavor already carries the
	// exact beta set claude-cli sends for that model on this account, so the
	// model id is the whole match key; the request body's thinking mode,
	// tools, and structured-output shape do not gate which flavor is replayed.
	return strings.TrimSpace(learned.ModelID) == strings.TrimSpace(request.ModelID)
}

func missingWireProfileError(wireProfile string) error {
	message := fmt.Sprintf(
		"anthropic wire flavor unseeded: configured wire profile %q has no learned claude-cli baseline",
		wireProfile,
	)

	return newWireFlavorSelectionError(ErrFlavorUnseeded, message)
}
