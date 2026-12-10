// Package wireseed registers built-in request shapes for empty baselines.
package wireseed

// Header is one request header in a seed shape.
type Header struct {
	Name  string
	Value string
}

// Shape is one representative request for a provider.
type Shape struct {
	Method   string
	URL      string
	Headers  []Header
	BodyKeys []string
	Model    string
}

// Seed is the set of shapes registered for one provider.
type Seed struct {
	Provider string
	Shapes   []Shape
}

// Registry collects seed constructors from provider packages.
type Registry struct {
	builders []func() Seed
}

// Register adds a seed constructor to the registry.
//
// The registry calls build only when [Registry.Seeds] runs.
//
// Example:
//
//	var registry wireseed.Registry
//	registry.Register(claudemitm.WireSeed)
//	fmt.Println(registry.Seeds()[0].Provider)
//	// Output: claude
func (r *Registry) Register(build func() Seed) {
	r.builders = append(r.builders, build)
}

// Seeds builds every registered seed in registration order.
//
// The daemon passes the result to the MITM seeding step after it opens the
// capture store.
//
// Example:
//
//	seeds := registry.Seeds()
//	fmt.Println(len(seeds))
func (r *Registry) Seeds() []Seed {
	seeds := make([]Seed, 0, len(r.builders))
	for _, build := range r.builders {
		seeds = append(seeds, build())
	}

	return seeds
}
