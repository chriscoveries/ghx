package resource

import (
	"strings"

	execctx "github.com/brunoborges/ghx/src/internal/context"
)

// BindExplicitRepo marks a context repo-bound when the command itself names its
// repository on the default host: an explicit -R/--repo, or a literal
// repos/OWNER/REPO API path. The checkout's origin is only a guess at what gh
// will target, so it never binds; GH_REPO binds in Resolve. Anything ambiguous
// (another host, two different repos, placeholders, an absolute URL, a
// malformed command) leaves the context unchanged and the read uncached.
func BindExplicitRepo(ctx execctx.ExecContext, args []string) execctx.ExecContext {
	if ctx.RepoBound || len(args) == 0 {
		return ctx
	}
	defaultHost := ctx.Host
	if defaultHost == "" {
		defaultHost = "github.com"
	}
	if args[0] == "api" {
		a := ParseAPI(args)
		if !a.Valid || a.Endpoint == "" || (a.Host != "" && !strings.EqualFold(a.Host, defaultHost)) {
			return ctx
		}
		if strings.Contains(a.Endpoint, "://") || strings.HasPrefix(a.Endpoint, "//") || strings.ContainsAny(a.Endpoint, "{}") {
			return ctx
		}
		path := strings.Split(strings.Trim(strings.SplitN(a.Endpoint, "?", 2)[0], "/"), "/")
		if len(path) < 3 || path[0] != "repos" {
			return ctx
		}
		host, repo := Repository(defaultHost, path[1]+"/"+path[2])
		if repo == "" || !strings.EqualFold(host, defaultHost) {
			return ctx
		}
		ctx.Repo, ctx.RepoBound = repo, true
		return ctx
	}
	bound := ""
	for i := 1; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		flag, value, equal := strings.Cut(args[i], "=")
		switch {
		case flag == "--repo" || flag == "-R":
			if !equal {
				if i+1 >= len(args) {
					return ctx
				}
				i++
				value = args[i]
			}
		case strings.HasPrefix(args[i], "-R") && len(args[i]) > 2:
			value = args[i][2:]
		default:
			continue
		}
		host, repo := Repository(defaultHost, value)
		if repo == "" || !strings.EqualFold(host, defaultHost) || (bound != "" && bound != repo) {
			return ctx
		}
		bound = repo
	}
	if bound != "" {
		ctx.Repo, ctx.RepoBound = bound, true
	}
	return ctx
}
