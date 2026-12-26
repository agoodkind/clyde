package adapter

import (
	"context"
	"testing"

	adapteropenai "goodkind.io/clyde/internal/adapter/openai"
	adapterprovider "goodkind.io/clyde/internal/adapter/provider"
	"goodkind.io/clyde/internal/authprofile"
)

func TestResolveAnthropicKeepAliveProfileSingleProfileListener(t *testing.T) {
	t.Parallel()

	const (
		singleProfilePort = 11440
		multiProfilePort  = 11441
		defaultPort       = 11434
	)

	dispatcher, err := authprofile.NewDispatcher(authprofile.DispatcherOptions{
		Loaders: map[authprofile.ProviderKey]authprofile.ProfileLoader{
			"anthropic": func(profile authprofile.ProfileID) (authprofile.TokenSource, error) {
				return authprofile.TokenSourceFunc(func(context.Context) (string, error) {
					return "tok-" + profile.String(), nil
				}), nil
			},
		},
		PortLogins: map[int]map[authprofile.ProviderKey][]authprofile.ProfileID{
			singleProfilePort: {
				"anthropic": {"work"},
			},
			multiProfilePort: {
				"anthropic": {"primary", "backup"},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	srv := &Server{
		deps: Deps{
			AuthDispatcher: dispatcher,
		},
	}

	singleCtx := authprofile.WithIngressPort(t.Context(), singleProfilePort)
	if got := srv.resolveAnthropicKeepAliveProfile(singleCtx); got != "work" {
		t.Fatalf("single-profile listener resolved %q, want %q", got, "work")
	}

	multiCtx := authprofile.WithIngressPort(t.Context(), multiProfilePort)
	multiCtx = authprofile.WithProfileOverride(multiCtx, "anthropic", "backup")
	if got := srv.resolveAnthropicKeepAliveProfile(multiCtx); got != "backup" {
		t.Fatalf("multi-profile override resolved %q, want %q", got, "backup")
	}

	defaultCtx := authprofile.WithIngressPort(t.Context(), defaultPort)
	if got := srv.resolveAnthropicKeepAliveProfile(defaultCtx); got != authprofile.DefaultProfile {
		t.Fatalf("default listener resolved %q, want %q", got, authprofile.DefaultProfile)
	}
}

func TestHasPromptCacheActivity(t *testing.T) {
	t.Parallel()

	written := 128
	zero := 0

	tests := []struct {
		name   string
		result adapterprovider.Result
		want   bool
	}{
		{
			name:   "no cache activity",
			result: adapterprovider.Result{},
			want:   false,
		},
		{
			name: "zero cache counts",
			result: adapterprovider.Result{
				Usage: adapteropenai.Usage{
					PromptTokensDetails: &adapteropenai.PromptTokensDetails{
						CachedTokens:     0,
						CacheWriteTokens: &zero,
					},
				},
			},
			want: false,
		},
		{
			name: "prompt tokens details cached tokens",
			result: adapterprovider.Result{
				Usage: adapteropenai.Usage{
					PromptTokensDetails: &adapteropenai.PromptTokensDetails{
						CachedTokens: 64,
					},
				},
			},
			want: true,
		},
		{
			name: "cache read tokens",
			result: adapterprovider.Result{
				Usage: adapteropenai.Usage{
					CacheReadTokens: 32,
				},
			},
			want: true,
		},
		{
			name: "prompt tokens details cache write tokens",
			result: adapterprovider.Result{
				Usage: adapteropenai.Usage{
					PromptTokensDetails: &adapteropenai.PromptTokensDetails{
						CacheWriteTokens: &written,
					},
				},
			},
			want: true,
		},
		{
			name: "cache write tokens",
			result: adapterprovider.Result{
				Usage: adapteropenai.Usage{
					CacheWriteTokens: 256,
				},
			},
			want: true,
		},
		{
			name: "derived cache creation tokens",
			result: adapterprovider.Result{
				DerivedCacheCreationTokens: 512,
			},
			want: true,
		},
	}

	for _, testCase := range tests {
		t.Run(
			testCase.name,
			func(t *testing.T) {
				t.Parallel()
				if got := hasPromptCacheActivity(testCase.result); got != testCase.want {
					t.Fatalf("hasPromptCacheActivity() = %v, want %v", got, testCase.want)
				}
			},
		)
	}
}
