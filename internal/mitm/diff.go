package mitm

import (
	"fmt"
	"sort"
	"strings"
)

// DiffReport is the structured output of comparing two Snapshot
// values. Empty Mismatches/Missing/Extra/FlavorReports means the two
// snapshots are equivalent under the snapshot contract.
type DiffReport struct {
	Upstream       string             `json:"upstream"`
	MissingFlavors []string           `json:"missing_flavors,omitempty"`
	ExtraFlavors   []string           `json:"extra_flavors,omitempty"`
	FlavorReports  []FlavorDiffReport `json:"flavor_reports,omitempty"`
}

// FlavorDiffReport captures divergence for one flavor that exists
// in both reference and candidate.
type FlavorDiffReport struct {
	Slug                  string         `json:"slug"`
	HeaderMissing         []string       `json:"header_missing,omitempty"`
	HeaderExtra           []string       `json:"header_extra,omitempty"`
	HeaderClassChanged    []DiffMismatch `json:"header_class_changed,omitempty"`
	HeaderValuesDiff      []DiffMismatch `json:"header_values_diff,omitempty"`
	BodyMissing           []string       `json:"body_missing,omitempty"`
	BodyExtra             []string       `json:"body_extra,omitempty"`
	BetaFingerprintChange *DiffMismatch  `json:"beta_fingerprint_change,omitempty"`
	UserAgentChange       *DiffMismatch  `json:"user_agent_change,omitempty"`
}

// HasDiverged reports whether any flavor or top-level shape diverged.
func (r DiffReport) HasDiverged() bool {
	if len(r.MissingFlavors) > 0 || len(r.ExtraFlavors) > 0 {
		return true
	}

	for _, fr := range r.FlavorReports {
		if fr.HasDiverged() {
			return true
		}
	}

	return false
}

// HasDiverged reports per-flavor divergence.
func (r FlavorDiffReport) HasDiverged() bool {
	return len(r.HeaderMissing) > 0 ||
		len(r.HeaderExtra) > 0 ||
		len(r.HeaderClassChanged) > 0 ||
		len(r.HeaderValuesDiff) > 0 ||
		len(r.BodyMissing) > 0 ||
		len(r.BodyExtra) > 0 ||
		r.BetaFingerprintChange != nil ||
		r.UserAgentChange != nil
}

// SummaryString renders a compact human-readable summary suitable
// for cron logs and CLI output.
func (r DiffReport) SummaryString() string {
	if !r.HasDiverged() {
		return "wire shape OK for upstream=" + r.Upstream
	}

	var b strings.Builder
	fmt.Fprintf(&b, "wire shape DRIFT for upstream=%s\n", r.Upstream)
	if len(r.MissingFlavors) > 0 {
		fmt.Fprintf(&b, "  missing flavors: %s\n", strings.Join(r.MissingFlavors, ", "))
	}

	if len(r.ExtraFlavors) > 0 {
		fmt.Fprintf(&b, "  extra flavors:   %s\n", strings.Join(r.ExtraFlavors, ", "))
	}

	for _, fr := range r.FlavorReports {
		if !fr.HasDiverged() {
			continue
		}

		fmt.Fprintf(&b, "  flavor %s\n", fr.Slug)
		if fr.UserAgentChange != nil {
			fmt.Fprintf(
				&b,
				"    user-agent: %s -> %s\n",
				fr.UserAgentChange.Expected,
				fr.UserAgentChange.Got,
			)
		}

		if fr.BetaFingerprintChange != nil {
			fmt.Fprintf(&b, "    beta fingerprint changed\n")
		}

		if len(fr.HeaderMissing) > 0 {
			fmt.Fprintf(&b, "    header missing: %s\n", strings.Join(fr.HeaderMissing, ", "))
		}

		if len(fr.HeaderExtra) > 0 {
			fmt.Fprintf(&b, "    header extra:   %s\n", strings.Join(fr.HeaderExtra, ", "))
		}

		if len(fr.HeaderClassChanged) > 0 {
			for _, m := range fr.HeaderClassChanged {
				fmt.Fprintf(&b, "    header %s class %s -> %s\n", m.Field, m.Expected, m.Got)
			}
		}

		if len(fr.HeaderValuesDiff) > 0 {
			for _, m := range fr.HeaderValuesDiff {
				fmt.Fprintf(&b, "    header %s values: %s -> %s\n", m.Field, m.Expected, m.Got)
			}
		}

		if len(fr.BodyMissing) > 0 {
			fmt.Fprintf(&b, "    body missing: %s\n", strings.Join(fr.BodyMissing, ", "))
		}

		if len(fr.BodyExtra) > 0 {
			fmt.Fprintf(&b, "    body extra:   %s\n", strings.Join(fr.BodyExtra, ", "))
		}
	}

	return b.String()
}

// DiffSnapshots compares two snapshots. The first argument is the local
// baseline or explicit reference; the second is the candidate observed
// in the latest capture.
func DiffSnapshots(reference, candidate Snapshot) DiffReport {
	report := DiffReport{
		Upstream:       reference.Upstream.Name,
		MissingFlavors: nil,
		ExtraFlavors:   nil,
		FlavorReports:  nil,
	}

	refFlavors := make(map[string]FlavorShape, len(reference.Flavors))
	for _, fl := range reference.Flavors {
		refFlavors[fl.Slug] = fl
	}

	candFlavors := make(map[string]FlavorShape, len(candidate.Flavors))
	for _, fl := range candidate.Flavors {
		candFlavors[fl.Slug] = fl
	}

	for slug := range refFlavors {
		if _, ok := candFlavors[slug]; !ok {
			report.MissingFlavors = append(report.MissingFlavors, slug)
		}
	}

	for slug := range candFlavors {
		if _, ok := refFlavors[slug]; !ok {
			report.ExtraFlavors = append(report.ExtraFlavors, slug)
		}
	}

	sort.Strings(report.MissingFlavors)
	sort.Strings(report.ExtraFlavors)

	common := make([]string, 0, len(refFlavors))
	for slug := range refFlavors {
		if _, ok := candFlavors[slug]; ok {
			common = append(common, slug)
		}
	}

	sort.Strings(common)

	for _, slug := range common {
		fr := diffFlavor(refFlavors[slug], candFlavors[slug])
		if fr.HasDiverged() {
			report.FlavorReports = append(report.FlavorReports, fr)
		}
	}

	return report
}

// DiffAdapterSnapshot compares an adapter egress snapshot against a captured
// upstream client reference snapshot. When an adapter flavor shares a slug
// with reference, those two flavors are compared directly. When an adapter
// flavor does not match any reference slug, it is compared against the best
// reference flavor (preferring a matching model feature vector, then an
// interactive flavor, then highest RecordCount) so adapter drift always
// surfaces concrete field, header, and beta differences.
func DiffAdapterSnapshot(reference, adapter Snapshot) DiffReport {
	upstream := reference.Upstream.Name
	if upstream == "" {
		upstream = adapter.Upstream.Name
	}

	report := DiffReport{
		Upstream:       upstream,
		MissingFlavors: nil,
		ExtraFlavors:   nil,
		FlavorReports:  nil,
	}

	if len(reference.Flavors) == 0 {
		for _, fl := range adapter.Flavors {
			report.ExtraFlavors = append(report.ExtraFlavors, fl.Slug)
		}

		sort.Strings(report.ExtraFlavors)

		return report
	}

	if len(adapter.Flavors) == 0 {
		for _, fl := range reference.Flavors {
			report.MissingFlavors = append(report.MissingFlavors, fl.Slug)
		}

		sort.Strings(report.MissingFlavors)

		return report
	}

	refBySlug := make(map[string]FlavorShape, len(reference.Flavors))
	for _, fl := range reference.Flavors {
		refBySlug[fl.Slug] = fl
	}

	adapterFlavors := append([]FlavorShape(nil), adapter.Flavors...)
	sort.Slice(
		adapterFlavors,
		func(i, j int) bool {
			return adapterFlavors[i].Slug < adapterFlavors[j].Slug
		},
	)

	for _, cand := range adapterFlavors {
		ref, ok := refBySlug[cand.Slug]
		if !ok {
			ref = bestReferenceFlavor(reference.Flavors, cand)
		}

		fr := diffFlavor(ref, cand)
		if fr.HasDiverged() {
			report.FlavorReports = append(report.FlavorReports, fr)
		}
	}

	return report
}

func bestReferenceFlavor(refs []FlavorShape, cand FlavorShape) FlavorShape {
	best := refs[0]
	for _, candidateRef := range refs[1:] {
		if referenceFlavorBetter(candidateRef, best, cand) {
			best = candidateRef
		}
	}

	return best
}

func referenceFlavorBetter(a, b, cand FlavorShape) bool {
	aModelMatch := sharesModelFeatureVector(a.FeatureVectors, cand.FeatureVectors)
	bModelMatch := sharesModelFeatureVector(b.FeatureVectors, cand.FeatureVectors)
	if aModelMatch != bModelMatch {
		return aModelMatch
	}

	aInteractive := isInteractiveFlavor(a)
	bInteractive := isInteractiveFlavor(b)
	if aInteractive != bInteractive {
		return aInteractive
	}

	if a.RecordCount != b.RecordCount {
		return a.RecordCount > b.RecordCount
	}

	return a.Slug < b.Slug
}

func sharesModelFeatureVector(a, b []RequestFeatures) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}

	models := make(map[string]bool, len(a))
	for _, fv := range a {
		modelID := strings.ToLower(strings.TrimSpace(fv.ModelID))
		if modelID != "" {
			models[modelID] = true
		}
	}

	for _, fv := range b {
		modelID := strings.ToLower(strings.TrimSpace(fv.ModelID))
		if modelID != "" && models[modelID] {
			return true
		}
	}

	return false
}

func isInteractiveFlavor(flavor FlavorShape) bool {
	if strings.Contains(strings.ToLower(flavor.Slug), "interactive") {
		return true
	}

	keys := flavorBodyKeys(flavor)

	return keys["tools"] || keys["system"]
}

func diffFlavor(ref, cand FlavorShape) FlavorDiffReport {
	out := FlavorDiffReport{
		Slug:                  ref.Slug,
		HeaderMissing:         nil,
		HeaderExtra:           nil,
		HeaderClassChanged:    nil,
		HeaderValuesDiff:      nil,
		BodyMissing:           nil,
		BodyExtra:             nil,
		BetaFingerprintChange: nil,
		UserAgentChange:       nil,
	}

	if ref.Signature.UserAgent != cand.Signature.UserAgent {
		out.UserAgentChange = &DiffMismatch{
			Field:    "user_agent",
			Expected: ref.Signature.UserAgent,
			Got:      cand.Signature.UserAgent,
			Reason:   "user agent changed",
		}
	}

	if ref.Signature.BetaFingerprint != cand.Signature.BetaFingerprint {
		out.BetaFingerprintChange = &DiffMismatch{
			Field:    "beta_fingerprint",
			Expected: ref.Signature.BetaFingerprint,
			Got:      cand.Signature.BetaFingerprint,
			Reason:   "beta fingerprint changed",
		}
	}

	refHeaders := indexHeaders(ref.Headers)
	candHeaders := indexHeaders(cand.Headers)

	for name, refHdr := range refHeaders {
		candHdr, ok := candHeaders[name]
		if !ok {
			out.HeaderMissing = append(out.HeaderMissing, name)
			continue
		}

		// A header that both sides agree is volatile (byte size, per-session id,
		// attestation blob) churns per request and carries no wire identity, so
		// only its presence matters: skip its class and value diffs. When the
		// two sides disagree on volatility the header changed shape between
		// baseline and candidate, which is real drift, so fall through and let
		// the class/value diff surface it.
		if refHdr.Volatile && candHdr.Volatile {
			continue
		}

		if refHdr.Classification != candHdr.Classification {
			out.HeaderClassChanged = append(
				out.HeaderClassChanged,
				DiffMismatch{
					Field:    name,
					Expected: string(refHdr.Classification),
					Got:      string(candHdr.Classification),
					Reason:   "header classification changed",
				},
			)
		}

		if refHdr.Classification == HeaderClassConstant ||
			refHdr.Classification == HeaderClassEnum {
			if !stringSlicesEqual(refHdr.ObservedValues, candHdr.ObservedValues) {
				out.HeaderValuesDiff = append(
					out.HeaderValuesDiff,
					DiffMismatch{
						Field:    name,
						Expected: strings.Join(refHdr.ObservedValues, "|"),
						Got:      strings.Join(candHdr.ObservedValues, "|"),
						Reason:   "header observed values changed",
					},
				)
			}
		}
	}

	for name := range candHeaders {
		if _, ok := refHeaders[name]; !ok {
			out.HeaderExtra = append(out.HeaderExtra, name)
		}
	}

	sort.Strings(out.HeaderMissing)
	sort.Strings(out.HeaderExtra)

	refKeys := flavorBodyKeys(ref)
	candKeys := flavorBodyKeys(cand)

	for k := range refKeys {
		if !candKeys[k] {
			out.BodyMissing = append(out.BodyMissing, k)
		}
	}

	for k := range candKeys {
		if !refKeys[k] {
			out.BodyExtra = append(out.BodyExtra, k)
		}
	}

	sort.Strings(out.BodyMissing)
	sort.Strings(out.BodyExtra)

	return out
}

func indexHeaders(hs []Header) map[string]Header {
	out := make(map[string]Header, len(hs))
	for _, h := range hs {
		out[strings.ToLower(h.Name)] = h
	}

	return out
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

func flavorBodyKeys(flavor FlavorShape) map[string]bool {
	if len(flavor.Signature.BodyKeys) > 0 {
		return stringSet(flavor.Signature.BodyKeys)
	}

	out := make(map[string]bool, len(flavor.Body.Fields))
	for _, field := range flavor.Body.Fields {
		if field.Name != "" {
			out[field.Name] = true
		}
	}

	return out
}

func stringSet(s []string) map[string]bool {
	out := make(map[string]bool, len(s))
	for _, v := range s {
		out[v] = true
	}

	return out
}
