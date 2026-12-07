package usecase

import (
	"context"
	"log/slog"
	"sort"
	"strings"
)

// EnvironmentLister reads a repo's GitHub deployment environments.
type EnvironmentLister interface {
	ListEnvironments(ctx context.Context, t Token, owner, repo string) ([]string, error)
}

// TargetResolver answers "where can this repo deploy" in the repo's own
// words: the environments admins' rules give a server, under the names the
// repo already uses on GitHub, plus the repo's GitHub environments that have
// no server yet.
type TargetResolver struct {
	access *AccessService
	tokens RepoTokens
	envs   EnvironmentLister
	log    *slog.Logger
}

// NewTargetResolver wires the resolver.
func NewTargetResolver(access *AccessService, tokens RepoTokens, envs EnvironmentLister, log *slog.Logger) *TargetResolver {
	return &TargetResolver{access: access, tokens: tokens, envs: envs, log: log}
}

// Resolve returns owner/repo's environments for u. If GitHub can't be read,
// it falls back to the rules' own names.
func (r *TargetResolver) Resolve(ctx context.Context, u User, owner, repo string) (TargetsView, error) {
	view, err := r.access.Targets(u, owner, repo)
	if err != nil {
		return TargetsView{}, err
	}
	if view.Targets == nil {
		view.Targets = []Target{}
	}
	view.Unassigned = []string{}
	names, err := r.githubEnvironments(ctx, owner, repo)
	if err != nil {
		r.log.Warn("couldn't read the repo's GitHub environments; showing rule names", "repo", owner+"/"+repo, "err", err)
		return view, nil
	}
	MergeGitHubEnvironments(&view, names)
	return view, nil
}

func (r *TargetResolver) githubEnvironments(ctx context.Context, owner, repo string) ([]string, error) {
	tok, err := r.tokens.TokenFor(ctx, owner)
	if err != nil {
		return nil, err
	}
	return r.envs.ListEnvironments(ctx, tok, owner, repo)
}

// MergeGitHubEnvironments renames each target to the repo's own spelling of
// its environment and lists the repo's environments no target covers.
func MergeGitHubEnvironments(view *TargetsView, names []string) {
	used := map[string]bool{}
	for i, t := range view.Targets {
		for _, n := range names {
			if SameEnvironment(n, t.Environment) {
				if !strings.EqualFold(n, t.Environment) {
					view.Targets[i].Rule = t.Environment
					view.Targets[i].Environment = n
				}
				used[strings.ToLower(n)] = true
				break
			}
		}
	}
	for _, n := range names {
		if used[strings.ToLower(n)] {
			continue
		}
		covered := false
		for _, t := range view.Targets {
			if SameEnvironment(n, t.Environment) {
				covered = true
				break
			}
		}
		if !covered {
			view.Unassigned = append(view.Unassigned, n)
		}
	}
	sort.Strings(view.Unassigned)
}
