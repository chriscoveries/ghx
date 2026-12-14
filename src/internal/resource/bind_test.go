package resource

import (
	"testing"

	execctx "github.com/brunoborges/ghx/src/internal/context"
)

// The argv shapes are the two that issued every post-install read on the fleet
// box: the merge engine's `pr view N -R OWNER/REPO --json ...` and the GitHub
// read helper's `api repos/OWNER/REPO/... -H Accept --include`. The repository is
// the public capture's own (testdata/resource), never a private fleet name.
func TestBindExplicitRepo(t *testing.T) {
	guess := execctx.ExecContext{Host: "github.com", Repo: "someone/checkout", TokenHash: "identity"}
	tests := []struct {
		name string
		args []string
		repo string
	}{
		{"engine pr view -R", []string{"pr", "view", "21", "-R", "brunoborges/ghx", "--json", "state"}, "brunoborges/ghx"},
		{"--repo=", []string{"pr", "view", "21", "--repo=brunoborges/ghx", "--json", "state"}, "brunoborges/ghx"},
		{"-R attached", []string{"pr", "view", "21", "-Rbrunoborges/ghx"}, "brunoborges/ghx"},
		{"host-qualified default host", []string{"pr", "view", "21", "-R", "github.com/brunoborges/ghx"}, "brunoborges/ghx"},
		{"read helper api path", []string{"api", "repos/brunoborges/ghx/pulls/21", "-H", "Accept: application/vnd.github+json", "--include"}, "brunoborges/ghx"},
		{"api leading slash and query", []string{"api", "/repos/brunoborges/ghx/pulls?state=open"}, "brunoborges/ghx"},
		{"api explicit default hostname", []string{"api", "--hostname", "github.com", "repos/brunoborges/ghx"}, "brunoborges/ghx"},
		{"no repo named: origin guess stays unbound", []string{"pr", "view", "21", "--json", "state"}, ""},
		{"other host -R", []string{"pr", "view", "21", "-R", "ghe.example/brunoborges/ghx"}, ""},
		{"two different repos", []string{"pr", "view", "21", "-R", "brunoborges/ghx", "--repo", "cli/cli"}, ""},
		{"-R without value", []string{"pr", "view", "21", "-R"}, ""},
		{"api placeholders", []string{"api", "repos/{owner}/{repo}/pulls"}, ""},
		{"api other hostname", []string{"api", "--hostname", "ghe.example", "repos/brunoborges/ghx"}, ""},
		{"api absolute URL", []string{"api", "https://api.github.com/repos/brunoborges/ghx"}, ""},
		{"api outside repos", []string{"api", "user"}, ""},
		{"api short repos path", []string{"api", "repos/brunoborges"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BindExplicitRepo(guess, tt.args)
			if tt.repo == "" {
				if got != guess {
					t.Fatalf("bound %+v, want the context unchanged", got)
				}
				return
			}
			if !got.RepoBound || got.Repo != tt.repo || got.Host != guess.Host || got.TokenHash != guess.TokenHash {
				t.Fatalf("got %+v, want repo %q bound", got, tt.repo)
			}
		})
	}
}

func TestBindExplicitRepoKeepsAnEnvironmentBinding(t *testing.T) {
	env := execctx.ExecContext{Host: "github.com", Repo: "brunoborges/ghx", RepoBound: true}
	got := BindExplicitRepo(env, []string{"pr", "view", "21", "-R", "cli/cli"})
	if got != env {
		t.Fatalf("GH_REPO binding changed to %+v", got)
	}
}
