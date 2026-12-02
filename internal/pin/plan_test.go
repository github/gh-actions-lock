package pin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/github/gh-actions-lock/internal/dep"
	"github.com/github/gh-actions-lock/internal/pipeline/checks"

	parserlock "github.com/github/actions-lockfile/go/pkg/lockfile"
	"github.com/github/gh-actions-lock/internal/ghapi/httpmock"
	"github.com/github/gh-actions-lock/internal/lockfile"
	"github.com/github/gh-actions-lock/internal/pinpool"
	"github.com/github/gh-actions-lock/internal/resolve"
	"github.com/github/gh-actions-lock/internal/tag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNarrowDirectDeps_PreservesRefWhenExactTagIsFromAnotherFamily(t *testing.T) {
	const sha = "94de994a9f6fffee200243214e17002e2920bb59"

	reg := &httpmock.Registry{}
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-send-mail/tags`),
		httpmock.JSONResponse(httpmock.TagListResponse("v18", sha, "v3.12.0", sha)),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-send-mail/releases`),
		httpmock.JSONResponse([]map[string]any{}),
	)

	deps := []dep.Dependency{{NWO: "dawidd6/action-send-mail", Ref: "v18", SHA: sha}}
	direct := lockfile.NewDirectTracker(
		[]parserlock.ActionRef{{Owner: "dawidd6", Repo: "action-send-mail", Ref: "v18"}},
		deps,
	)
	rewrites := make(map[string]string)

	narrowDirectDeps(
		context.Background(),
		PlanOptions{Tagger: tag.NewListerForTest(t, reg)},
		deps,
		nil,
		direct,
		rewrites,
		make(map[int]bool),
	)

	assert.Equal(t, "v18", deps[0].Ref)
	assert.Empty(t, rewrites)
}

func TestNarrowDirectDeps_PathPrefixedRefNarrowsWithinItsFamily(t *testing.T) {
	const sha = "5555555555555555555555555555555555555555"

	reg := &httpmock.Registry{}
	reg.Register(
		httpmock.REST("GET", `repos/octo/tools/tags`),
		httpmock.JSONResponse(httpmock.TagListResponse(
			"v2.0.0", sha,
			"lint/v0.9.0", sha,
			"verify/v0.5.1", sha,
			"verify/v0.4.0", sha,
		)),
	)
	reg.Register(
		httpmock.REST("GET", `repos/octo/tools/releases`),
		httpmock.JSONResponse([]map[string]any{}),
	)

	deps := []dep.Dependency{{NWO: "octo/tools", Path: "verify", Ref: "verify/v0", SHA: sha}}
	direct := lockfile.NewDirectTracker(
		[]parserlock.ActionRef{{Owner: "octo", Repo: "tools", Path: "verify", Ref: "verify/v0"}},
		deps,
	)
	rewrites := make(map[string]string)

	narrowDirectDeps(
		context.Background(),
		PlanOptions{Tagger: tag.NewListerForTest(t, reg)},
		deps,
		nil,
		direct,
		rewrites,
		make(map[int]bool),
	)

	assert.Equal(t, "verify/v0.5.1", deps[0].Ref)
	assert.Equal(t, map[string]string{"octo/tools@verify/v0": "octo/tools@verify/v0.5.1"}, rewrites)
}

func TestNarrowDirectDeps_SameNWOSiblingRefsNormalizeIndependently(t *testing.T) {
	const (
		patchSHA = "4444444444444444444444444444444444444444"
		bareSHA  = "2121212121212121212121212121212121212121"
	)

	reg := &httpmock.Registry{}

	httpmock.NoTagsNamed(reg, "actions", "checkout")
	reg.Register(
		httpmock.REST("GET", `repos/actions/checkout/tags`),
		httpmock.JSONResponse(httpmock.TagListResponse("v4.2.1", patchSHA, "v21", bareSHA)),
	)
	reg.Register(
		httpmock.REST("GET", `repos/actions/checkout/tags`),
		httpmock.JSONResponse(httpmock.TagListResponse("v4.2.1", patchSHA, "v21", bareSHA)),
	)
	reg.Register(
		httpmock.REST("GET", `repos/actions/checkout/releases`),
		httpmock.JSONResponse([]map[string]any{}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/actions/checkout$`),
		httpmock.JSONResponse(map[string]any{"default_branch": "main"}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/actions/checkout/git/ref/heads/main`),
		httpmock.JSONResponse(map[string]any{
			"ref": "refs/heads/main", "object": map[string]any{"sha": bareSHA, "type": "commit"},
		}),
	)

	deps := []dep.Dependency{
		{NWO: "actions/checkout", Ref: "v4", SHA: patchSHA},
		{NWO: "actions/checkout", Ref: bareSHA, SHA: bareSHA},
	}
	refs := []parserlock.ActionRef{
		{Owner: "actions", Repo: "checkout", Ref: "v4"},
		{Owner: "actions", Repo: "checkout", Ref: bareSHA},
	}
	direct := lockfile.NewDirectTracker(refs, deps)
	rewrites := make(map[string]string)
	preserved := make(map[int]bool)
	tagger := tag.NewListerForTest(t, reg)

	narrowDirectDeps(context.Background(), PlanOptions{Tagger: tagger}, deps, nil, direct, rewrites, preserved)

	resolver, err := resolve.New("github.com", pinpool.New(2, nil), resolve.WithTransport(reg))
	require.NoError(t, err)
	reverseRewrites, issues, err := reverseLookupRewrites(
		context.Background(),
		PlanOptions{Resolver: resolver},
		checks.WorkflowReport{},
		deps,
		direct,
		preserved,
		nil,
	)
	require.NoError(t, err)
	assert.Empty(t, issues)
	assert.Equal(t, "v4.2.1", deps[0].Ref)
	assert.Equal(t, "v21", deps[1].Ref)
	assert.Equal(t, "actions/checkout@v21", reverseRewrites["actions/checkout@"+bareSHA])
}

// An incomplete graph must not become an apparently complete lockfile.
func TestPlanWorkflow_PartialResolutionFailure(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	goodSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	// Both refs fold into one batched query: a0=good/action resolves,
	// a1=bad/private is null (repo not found).
	reg.Register(
		httpmock.GraphQLForRepo("good", "action"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": map[string]any{
					"nameWithOwner": "good/action",
					"object": map[string]any{
						"oid":  goodSHA,
						"file": map[string]any{"object": map[string]any{"text": "name: Good\nruns:\n  using: node20\n"}},
					},
				},
				"a1": nil,
			},
		}),
	)

	pool := pinpool.New(2, nil)
	resolver, err := resolve.New("github.com", pool, resolve.WithTransport(reg))
	require.NoError(t, err)

	wr := checks.WorkflowReport{
		Path: ".github/workflows/test.yml",
		Findings: []checks.Finding{
			{
				ActionRef:  &parserlock.ActionRef{Owner: "good", Repo: "action", Ref: "v1"},
				Category:   "unpinned",
				Severity:   checks.SeverityWarning,
				Confidence: checks.ConfidenceHigh,
			},
			{
				ActionRef:  &parserlock.ActionRef{Owner: "bad", Repo: "private", Ref: "main"},
				Category:   "unpinned",
				Severity:   checks.SeverityWarning,
				Confidence: checks.ConfidenceHigh,
			},
		},
		ActionRefs: []parserlock.ActionRef{
			{Owner: "good", Repo: "action", Ref: "v1"},
			{Owner: "bad", Repo: "private", Ref: "main"},
		},
	}

	opts := PlanOptions{
		Resolver: resolver,
		Pool:     pool,
	}

	result, err := planWorkflow(context.Background(), wr, opts, func(string) {})
	require.NoError(t, err)
	require.Len(t, result.entries, 2)
	for _, entry := range result.entries {
		assert.Equal(t, Unresolved, entry.Resolution)
		assert.Contains(t, entry.Reason, "bad/private@main")
	}
	assert.Empty(t, result.wplans)
}

func TestPlanWorkflow_AllResolutionsFail(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	// Both refs fold into one batched query; a0=bad/one and a1=bad/two are
	// both null (repos not found).
	reg.Register(
		httpmock.GraphQLForRepo("bad", "one"),
		httpmock.JSONResponse(map[string]any{"data": map[string]any{"a0": nil, "a1": nil}}),
	)

	pool := pinpool.New(2, nil)
	resolver, err := resolve.New("github.com", pool, resolve.WithTransport(reg))
	require.NoError(t, err)

	wr := checks.WorkflowReport{
		Path: ".github/workflows/test.yml",
		Findings: []checks.Finding{
			{
				ActionRef:  &parserlock.ActionRef{Owner: "bad", Repo: "one", Ref: "v1"},
				Category:   "unpinned",
				Severity:   checks.SeverityWarning,
				Confidence: checks.ConfidenceHigh,
			},
			{
				ActionRef:  &parserlock.ActionRef{Owner: "bad", Repo: "two", Ref: "main"},
				Category:   "unpinned",
				Severity:   checks.SeverityWarning,
				Confidence: checks.ConfidenceHigh,
			},
		},
		ActionRefs: []parserlock.ActionRef{
			{Owner: "bad", Repo: "one", Ref: "v1"},
			{Owner: "bad", Repo: "two", Ref: "main"},
		},
	}

	result, err := planWorkflow(context.Background(), wr, PlanOptions{
		Resolver: resolver,
		Pool:     pool,
	}, func(string) {})
	require.NoError(t, err)
	require.Len(t, result.entries, 2)
	for _, entry := range result.entries {
		assert.Equal(t, Unresolved, entry.Resolution)
		assert.Contains(t, entry.Reason, "not found")
	}
	assert.Empty(t, result.wplans)
}

func newTransitivePlanFixture(t *testing.T, compSHA, transSHA string) (*resolve.Resolver, *pinpool.Pool, *tag.Lister) {
	t.Helper()
	reg := &httpmock.Registry{}
	t.Cleanup(func() { reg.Verify(t) })

	reg.Register(
		httpmock.GraphQLForRepo("comp", "action"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": map[string]any{
					"nameWithOwner": "comp/action",
					"object": map[string]any{
						"oid": compSHA,
						"file": map[string]any{"object": map[string]any{
							"text": "name: Comp\nruns:\n  using: composite\n  steps:\n    - uses: trans/dep@v2\n",
						}},
					},
				},
			},
		}),
	)
	reg.Register(
		httpmock.GraphQLForRepo("trans", "dep"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": map[string]any{
					"nameWithOwner": "trans/dep",
					"object": map[string]any{
						"oid":  transSHA,
						"file": map[string]any{"object": map[string]any{"text": "name: Trans\nruns:\n  using: node20\n"}},
					},
				},
			},
		}),
	)
	pool := pinpool.New(2, nil)
	resolver, err := resolve.New("github.com", pool, resolve.WithTransport(reg))
	require.NoError(t, err)
	return resolver, pool, tag.NewListerForTest(t, reg)
}

// TestPlanWorkflow_TransitiveDepUsesDiscoveredRef verifies that a transitive
// dependency keeps the composite's declared ref when it's a valid symbolic ref
// (tag/branch). Only bare-SHA refs are replaced by ReverseLookup's discovery.
func TestPlanWorkflow_TransitiveDepUsesDiscoveredRef(t *testing.T) {
	compSHA := "1111111111111111111111111111111111111111"
	transSHA := "2222222222222222222222222222222222222222"
	resolver, pool, tagger := newTransitivePlanFixture(t, compSHA, transSHA)

	wr := checks.WorkflowReport{
		Path: ".github/workflows/test.yml",
		Findings: []checks.Finding{
			{
				ActionRef:  &parserlock.ActionRef{Owner: "comp", Repo: "action", Ref: "v1.0.0"},
				Category:   "unpinned",
				Severity:   checks.SeverityWarning,
				Confidence: checks.ConfidenceHigh,
			},
		},
		ActionRefs: []parserlock.ActionRef{
			{Owner: "comp", Repo: "action", Ref: "v1.0.0"},
		},
	}

	opts := PlanOptions{
		Resolver: resolver,
		Pool:     pool,
		Tagger:   tagger,
	}

	result, err := planWorkflow(context.Background(), wr, opts, func(string) {})
	require.NoError(t, err)

	byNWO := make(map[string]Entry, len(result.entries))
	for _, e := range result.entries {
		byNWO[e.NWO] = e
	}

	trans, ok := byNWO["trans/dep"]
	require.True(t, ok, "transitive dep should be pinned")
	assert.Equal(t, "v2", trans.Ref, "transitive ref must stay as the composite declared it")
	assert.Equal(t, transSHA, trans.SHA)
	assert.False(t, trans.Direct, "transitive dep must not be marked Direct")
	assert.Contains(t, trans.RequiredBy, "comp/action@v1.0.0")

	comp, ok := byNWO["comp/action"]
	require.True(t, ok, "direct composite should be pinned")
	assert.Equal(t, "v1.0.0", comp.Ref)
	assert.True(t, comp.Direct, "composite is a direct workflow use")
}

func TestPlanWorkflow_NewCompositeEdgeToRecordedDirectDep(t *testing.T) {
	compSHA := "1111111111111111111111111111111111111111"
	transSHA := "2222222222222222222222222222222222222222"
	resolver, pool, tagger := newTransitivePlanFixture(t, compSHA, transSHA)

	direct := parserlock.ActionRef{Owner: "trans", Repo: "dep", Ref: "v2"}
	wr := checks.WorkflowReport{
		Path: ".github/workflows/test.yml",
		Findings: []checks.Finding{{
			ActionRef:  &parserlock.ActionRef{Owner: "comp", Repo: "action", Ref: "v1.0.0"},
			Category:   "unpinned",
			Severity:   checks.SeverityWarning,
			Confidence: checks.ConfidenceHigh,
		}},
		ActionRefs: []parserlock.ActionRef{{Owner: "comp", Repo: "action", Ref: "v1.0.0"}, direct},
		Inventory: []checks.InventoryEntry{{
			Dep:    dep.Dependency{NWO: "trans/dep", Ref: "v2", SHA: transSHA},
			Direct: true,
		}},
	}

	result, err := planWorkflow(context.Background(), wr, PlanOptions{Resolver: resolver, Pool: pool, Tagger: tagger}, func(string) {})
	require.NoError(t, err)

	rec := &Record{Entries: result.entries}
	assert.Equal(t, []string{"comp/action@v1.0.0"}, buildParentMap(rec, wr.Path)["trans/dep@v2"],
		"the new composite's edge to the recorded dep must survive")
	assert.True(t, buildDirectKeys(rec, wr.Path)["trans/dep@v2"], "the recorded dep stays a direct root")
}

// TestNarrowVerifiedEntries_StickyPrecision locks the fast-path narrowing
// guard: an already-recorded direct dep the user kept at an imprecise semver
// ref (v4) must not be narrowed to a full tag on a no-op re-pin, and a
// non-version ref (main) must not be narrowed either (it's an intentional
// choice). Only imprecise semver refs (v4, v4.2) are narrowing candidates.
func TestNarrowVerifiedEntries_StickyPrecision(t *testing.T) {
	const sha = "abc1230000000000000000000000000000000000"

	// A live Tagger that *would* narrow: actions/checkout publishes a full
	// semver tag at the same commit as the imprecise ref. Only the guard, not
	// the absence of a Tagger, may spare a sticky entry.
	newTagger := func(t *testing.T) (*tag.Lister, *httpmock.Registry) {
		reg := &httpmock.Registry{}
		reg.Register(
			httpmock.REST("GET", `repos/actions/checkout/tags`),
			httpmock.JSONResponse([]any{
				map[string]any{"name": "v4", "commit": map[string]any{"sha": sha}},
				map[string]any{"name": "v4.2.1", "commit": map[string]any{"sha": sha}},
			}),
		)
		return tag.NewListerForTest(t, reg), reg
	}

	// Empty Findings => NeedsAttention() false => verified fast path.
	fastPathReport := func(ref string) checks.WorkflowReport {
		return checks.WorkflowReport{
			Path: ".github/workflows/ci.yml",
			Inventory: []checks.InventoryEntry{{
				Dep:    dep.Dependency{NWO: "actions/checkout", Ref: ref, SHA: sha},
				File:   ".github/workflows/ci.yml",
				Direct: true,
			}},
		}
	}

	t.Run("imprecise v4 marked sticky is left as v4", func(t *testing.T) {
		tagger, _ := newTagger(t)
		opts := PlanOptions{
			Tagger:              tagger,
			Resolver:            tagResolver(t, "actions", "checkout", "v4.2.1", sha),
			prevImpreciseFamily: map[string]bool{"actions/checkout@": true},
		}

		result, err := planWorkflow(context.Background(), fastPathReport("v4"), opts, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, "v4", result.entries[0].Ref, "sticky v4 must not be narrowed")
		assert.Empty(t, result.entries[0].AutoFixedRef, "no auto-fix should be recorded")
		require.Len(t, result.wplans, 1)
		assert.Empty(t, result.wplans[0].Rewrites, "no workflow rewrite for a sticky entry")
	})

	t.Run("sticky tag family does not block another family in the same repo", func(t *testing.T) {
		reg := &httpmock.Registry{}
		reg.RegisterReusable(
			httpmock.REST("GET", `repos/actions/checkout/tags`),
			httpmock.JSONResponse([]any{
				map[string]any{"name": "build/v0", "commit": map[string]any{"sha": sha}},
				map[string]any{"name": "build/v0.5.1", "commit": map[string]any{"sha": sha}},
			}),
		)
		opts := PlanOptions{
			Tagger:              tag.NewListerForTest(t, reg),
			Resolver:            tagResolver(t, "actions", "checkout", "build/v0.5.1", sha),
			prevImpreciseFamily: map[string]bool{"actions/checkout@verify/": true},
		}
		report := fastPathReport("build/v0")
		report.ActionRefs = []parserlock.ActionRef{{Owner: "actions", Repo: "checkout", Ref: "build/v0"}}

		result, err := planWorkflow(context.Background(), report, opts, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, "build/v0.5.1", result.entries[0].Ref)
		assert.Equal(t, "build/v0", result.entries[0].AutoFixedRef)
	})

	t.Run("sticky sibling does not suppress SHA metadata repair", func(t *testing.T) {
		tagger, _ := newTagger(t)
		report := fastPathReport(sha)
		report.Inventory[0].Dep.Tag = "v4.2.1"
		report.ActionRefs = []parserlock.ActionRef{{
			Owner: "actions",
			Repo:  "checkout",
			Ref:   sha,
		}}
		opts := PlanOptions{
			Tagger:              tagger,
			Resolver:            tagResolver(t, "actions", "checkout", "v4.2.1", sha),
			prevImpreciseFamily: map[string]bool{"actions/checkout@": true},
		}

		result, err := planWorkflow(context.Background(), report, opts, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, "v4.2.1", result.entries[0].Ref)
		assert.Equal(t, sha, result.entries[0].AutoFixedRef)
		require.Len(t, result.wplans, 1)
		assert.Equal(t,
			map[string]string{"actions/checkout@" + sha: "actions/checkout@v4.2.1"},
			result.wplans[0].Rewrites,
		)
	})

	t.Run("SHA metadata does not rewrite to itself", func(t *testing.T) {
		tagger, _ := newTagger(t)
		report := fastPathReport(sha)
		report.Inventory[0].Dep.Branch = sha
		report.ActionRefs = []parserlock.ActionRef{{
			Owner: "actions",
			Repo:  "checkout",
			Ref:   sha,
		}}

		result, err := planWorkflow(context.Background(), report, PlanOptions{Tagger: tagger}, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, sha, result.entries[0].Ref)
		assert.Empty(t, result.entries[0].AutoFixedRef)
		assert.Empty(t, result.wplans[0].Rewrites)
	})

	t.Run("SHA metadata repairs to branch", func(t *testing.T) {
		tagger, reg := newTagger(t)
		httpmock.NoTagsNamed(reg, "actions", "checkout")
		reg.Register(httpmock.REST("GET", `repos/actions/checkout/git/ref/heads/main`),
			httpmock.JSONResponse(map[string]any{
				"ref": "refs/heads/main", "object": map[string]any{"sha": sha, "type": "commit"},
			}))
		resolver, err := resolve.New("github.com", pinpool.New(2, nil), resolve.WithTransport(reg))
		require.NoError(t, err)
		report := fastPathReport(sha)
		report.Inventory[0].Dep.Branch = "main"
		report.ActionRefs = []parserlock.ActionRef{{
			Owner: "actions",
			Repo:  "checkout",
			Ref:   sha,
		}}

		result, err := planWorkflow(context.Background(), report, PlanOptions{Tagger: tagger, Resolver: resolver}, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, "main", result.entries[0].Ref)
		assert.Equal(t, sha, result.entries[0].AutoFixedRef)
		assert.Equal(t,
			map[string]string{"actions/checkout@" + sha: "actions/checkout@main"},
			result.wplans[0].Rewrites,
		)
	})

	t.Run("SHA metadata never repairs to a tag-shadowed branch", func(t *testing.T) {
		tagger, reg := newTagger(t)
		reg.Register(httpmock.REST("GET", `repos/actions/checkout/git/ref/heads/main`),
			httpmock.JSONResponse(httpmock.GitRefResponse("refs/heads/main", sha)))
		reg.Register(httpmock.REST("GET", `repos/actions/checkout/git/ref/tags/main`),
			httpmock.JSONResponse(httpmock.GitRefResponse("refs/tags/main", "dddddddddddddddddddddddddddddddddddddddd")))
		resolver, err := resolve.New("github.com", pinpool.New(2, nil), resolve.WithTransport(reg))
		require.NoError(t, err)
		report := fastPathReport(sha)
		report.Inventory[0].Dep.Branch = "main"
		report.ActionRefs = []parserlock.ActionRef{{Owner: "actions", Repo: "checkout", Ref: sha}}

		result, err := planWorkflow(context.Background(), report, PlanOptions{Tagger: tagger, Resolver: resolver}, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, sha, result.entries[0].Ref, "@main would name the tag's commit")
		assert.Empty(t, result.wplans[0].Rewrites)
	})

	t.Run("SHA metadata repairs to a non-semver tag at the commit", func(t *testing.T) {
		tagger, reg := newTagger(t)
		reg.Register(httpmock.REST("GET", `repos/actions/checkout/git/ref/tags/z-129$`),
			httpmock.JSONResponse(httpmock.GitRefResponse("refs/tags/z-129", sha)))
		resolver, err := resolve.New("github.com", pinpool.New(2, nil), resolve.WithTransport(reg))
		require.NoError(t, err)
		report := fastPathReport(sha)
		// A non-semver recorded ref is stored as a branch name.
		report.Inventory[0].Dep.Branch = "z-129"
		report.ActionRefs = []parserlock.ActionRef{{Owner: "actions", Repo: "checkout", Ref: sha}}

		result, err := planWorkflow(context.Background(), report, PlanOptions{Tagger: tagger, Resolver: resolver}, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, "z-129", result.entries[0].Ref)
		assert.Equal(t, map[string]string{"actions/checkout@" + sha: "actions/checkout@z-129"}, result.wplans[0].Rewrites)
	})

	t.Run("repair preserves source NWO spelling", func(t *testing.T) {
		tagger, _ := newTagger(t)
		report := fastPathReport(sha)
		report.Inventory[0].Dep.Tag = "v4.2.1"
		report.ActionRefs = []parserlock.ActionRef{{
			Owner: "Actions",
			Repo:  "Checkout",
			Ref:   sha,
		}}

		result, err := planWorkflow(context.Background(), report, PlanOptions{Tagger: tagger, Resolver: tagResolver(t, "actions", "checkout", "v4.2.1", sha)}, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, "v4.2.1", result.entries[0].Ref)
		assert.Equal(t,
			map[string]string{"Actions/Checkout@" + sha: "Actions/Checkout@v4.2.1"},
			result.wplans[0].Rewrites,
		)
	})

	t.Run("repair declines conflicting symbolic target", func(t *testing.T) {
		tagger, _ := newTagger(t)
		store, err := lockfile.LoadState(t.TempDir(), fakeMeta{})
		require.NoError(t, err)
		target := dep.Dependency{
			NWO:      "actions/checkout",
			Ref:      "v4.2.1",
			SHA:      "def4560000000000000000000000000000000000",
			HashAlgo: "sha1",
		}
		require.NoError(t, store.Set(context.Background(), "other.yml",
			[]dep.Dependency{target}, nil, map[string]bool{target.Key(): true}))

		report := fastPathReport(sha)
		report.Inventory[0].Dep.Tag = target.Ref
		report.ActionRefs = []parserlock.ActionRef{{
			Owner: "actions",
			Repo:  "checkout",
			Ref:   sha,
		}}

		result, err := planWorkflow(context.Background(), report, PlanOptions{Tagger: tagger, Store: store}, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, sha, result.entries[0].Ref)
		assert.Empty(t, result.entries[0].AutoFixedRef)
		assert.Empty(t, result.wplans[0].Rewrites)
	})

	t.Run("branch ref main is NOT narrowed", func(t *testing.T) {
		// main is not version-shaped, so narrowing must not touch it.
		// Non-version refs are intentional choices (e.g. vercel/next.js@canary).
		opts := PlanOptions{Tagger: nil, prevImpreciseFamily: map[string]bool{}}

		result, err := planWorkflow(context.Background(), fastPathReport("main"), opts, func(string) {})
		require.NoError(t, err)

		require.Len(t, result.entries, 1)
		assert.Equal(t, "main", result.entries[0].Ref, "branch ref should stay as-is")
		assert.Equal(t, "", result.entries[0].AutoFixedRef)
		require.Len(t, result.wplans, 1)
		assert.Nil(t, result.wplans[0].Rewrites)
	})
}

func TestPlanPreservesDifferentHistoricalSHAsOnSameBranch(t *testing.T) {
	const headSHA = "cccccccccccccccccccccccccccccccccccccccc"
	shas := []string{
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	for _, tt := range []struct {
		name   string
		locked int
	}{
		{name: "fresh lockfile"},
		{name: "existing lockfile", locked: 2},
		{name: "new workflow with existing lockfile", locked: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := &httpmock.Registry{}
			httpmock.NoTagsNamed(reg, "owner", "action")
			defer reg.Verify(t)
			reg.Register(httpmock.REST("GET", `repos/owner/action/git/ref/heads/main`),
				httpmock.JSONResponse(map[string]any{
					"ref": "refs/heads/main", "object": map[string]any{"sha": headSHA, "type": "commit"},
				}))
			if tt.locked < len(shas) {
				reg.Register(httpmock.REST("GET", `repos/owner/action$`),
					httpmock.JSONResponse(map[string]any{"default_branch": "main"}))
				reg.Register(httpmock.REST("GET", `repos/owner/action/tags`),
					httpmock.JSONResponse(httpmock.TagListResponse()))
				for _, sha := range shas[tt.locked:] {
					reg.Register(httpmock.REST("GET", `repos/owner/action/compare/`+sha+`\.\.\.`+headSHA),
						httpmock.JSONResponse(httpmock.CompareAncestorResponse(sha)))
				}
			}
			pool := pinpool.New(2, nil)
			resolver, err := resolve.New("github.com", pool, resolve.WithTransport(reg))
			require.NoError(t, err)
			report := &checks.Report{}
			for i, sha := range shas {
				d := dep.Dependency{Hostname: "github.com", NWO: "owner/action", Ref: sha, SHA: sha, Branch: "main"}
				resolver.SeedFromLockfile([]dep.Dependency{d})
				wr := checks.WorkflowReport{
					Path:       ".github/workflows/" + sha + ".yml",
					ActionRefs: []parserlock.ActionRef{{Owner: "owner", Repo: "action", Ref: sha}},
				}
				if i < tt.locked {
					wr.Inventory = []checks.InventoryEntry{{Dep: d, File: wr.Path, Direct: true}}
				} else {
					wr.Findings = []checks.Finding{{Category: checks.NotPinned, Severity: checks.SeverityError}}
				}
				report.Workflows = append(report.Workflows, wr)
			}

			record, err := Plan(context.Background(), report, PlanOptions{
				Resolver: resolver, Tagger: tag.NewListerForTest(t, reg), Pool: pool,
			})
			require.NoError(t, err)
			require.Len(t, record.Entries, len(shas))
			for i, entry := range record.Entries {
				assert.Equal(t, shas[i], entry.Ref)
				assert.Equal(t, shas[i], entry.SHA)
				assert.Equal(t, "main", entry.OnBranch)
			}
			require.Len(t, record.Workflows, len(shas))
			for _, wp := range record.Workflows {
				assert.Empty(t, wp.Rewrites)
			}
		})
	}
}

func TestPlanNormalizationRespectsLockedTarget(t *testing.T) {
	const (
		oldSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		headSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	for _, tt := range []struct {
		name      string
		nwo       string
		lockedRef string
		lockedSHA string
		tag       string
		wantRef   string
	}{
		{
			name: "branch pinned to another commit", nwo: "owner/action",
			lockedRef: "main", lockedSHA: oldSHA, wantRef: headSHA,
		},
		{
			name: "tag pinned to another commit", nwo: "owner/action",
			lockedRef: "v1.0.0", lockedSHA: oldSHA, tag: "v1.0.0", wantRef: headSHA,
		},
		{
			name: "matching branch pin permits normalization", nwo: "owner/action",
			lockedRef: "main", lockedSHA: headSHA, wantRef: "main",
		},
		{
			name: "matching tag pin permits normalization", nwo: "owner/action",
			lockedRef: "v1.0.0", lockedSHA: headSHA, tag: "v1.0.0", wantRef: "v1.0.0",
		},
		{
			name: "repository case does not bypass locked pin", nwo: "Owner/Action",
			lockedRef: "main", lockedSHA: oldSHA, wantRef: headSHA,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reg := &httpmock.Registry{}
			reg.RegisterReusable(httpmock.REST("GET", `/git/ref/tags/`), httpmock.StatusResponse(404))
			defer reg.Verify(t)
			reg.Register(httpmock.REST("GET", `repos/`+tt.nwo+`$`),
				httpmock.JSONResponse(map[string]any{"default_branch": "main"}))
			wantBranch := ""
			if tt.tag == "" {
				wantBranch = "main"
				reg.Register(httpmock.REST("GET", `repos/`+tt.nwo+`/git/ref/heads/main`),
					httpmock.JSONResponse(map[string]any{
						"ref": "refs/heads/main", "object": map[string]any{"sha": headSHA, "type": "commit"},
					}))
			}
			tags := httpmock.TagListResponse()
			if tt.tag != "" {
				tags = httpmock.TagListResponse(tt.tag, headSHA)
			}
			reg.Register(httpmock.REST("GET", `repos/`+tt.nwo+`/tags`), httpmock.JSONResponse(tags))
			store, err := lockfile.LoadState(t.TempDir(), fakeMeta{})
			require.NoError(t, err)
			locked := dep.Dependency{Hostname: "github.com", NWO: "owner/action", Ref: tt.lockedRef, SHA: tt.lockedSHA}
			require.NoError(t, store.Set(context.Background(), "existing.yml", []dep.Dependency{locked}, nil, nil))
			pool := pinpool.New(2, nil)
			resolver, err := resolve.New("github.com", pool, resolve.WithTransport(reg))
			require.NoError(t, err)
			resolver.SeedFromLockfile([]dep.Dependency{{Hostname: "github.com", NWO: tt.nwo, Ref: headSHA, SHA: headSHA}})
			owner, repo := splitNWO(tt.nwo)
			report := &checks.Report{Workflows: []checks.WorkflowReport{
				{
					Path:      ".github/workflows/existing.yml",
					Inventory: []checks.InventoryEntry{{Dep: locked, Direct: true}},
				},
				{
					Path:       ".github/workflows/new.yml",
					ActionRefs: []parserlock.ActionRef{{Owner: owner, Repo: repo, Ref: headSHA}},
					Findings:   []checks.Finding{{Category: checks.NotPinned, Severity: checks.SeverityError}},
				},
			}}

			record, err := Plan(context.Background(), report, PlanOptions{
				Resolver: resolver, Tagger: tag.NewListerForTest(t, reg), Store: store, Pool: pool,
			})
			require.NoError(t, err)
			require.Len(t, record.Entries, 2)
			assert.Equal(t, tt.lockedRef, record.Entries[0].Ref)
			assert.Equal(t, tt.lockedSHA, record.Entries[0].SHA)
			assert.Equal(t, tt.wantRef, record.Entries[1].Ref)
			assert.Equal(t, headSHA, record.Entries[1].SHA)
			assert.Equal(t, wantBranch, record.Entries[1].OnBranch)
			assert.Equal(t, tt.tag, record.Entries[1].Tag)
			require.Len(t, record.Workflows, 2)
			assert.Empty(t, record.Workflows[0].Rewrites)
			if tt.wantRef == headSHA {
				assert.Empty(t, record.Workflows[1].Rewrites)
			} else {
				assert.Equal(t, map[string]string{tt.nwo + "@" + headSHA: tt.nwo + "@" + tt.wantRef}, record.Workflows[1].Rewrites)
			}
		})
	}
}

// TestNarrowVerifiedEntries_SHARepairRequiresTagAtCommit is #174: the
// recorded tag of a full-SHA entry is lock data, not proof. Rewriting
// `uses:` to a tag that doesn't point at the locked commit would launder a
// fork commit under a benign-looking tag.
func TestNarrowVerifiedEntries_SHARepairRequiresTagAtCommit(t *testing.T) {
	const (
		sha   = "373d742f768e37e4e68d84ada06be93fb2ce64d8"
		other = "d23441a49e5d9e4ba0dd8e0f0b5b86ff8ad2e2d5"
	)
	tests := []struct {
		name    string
		tags    []string
		wantRef string
	}{
		{"tag at another commit", []string{"v6.1.0", other}, sha},
		{"tag missing upstream", []string{"v4.2.2", other}, sha},
		{"tag at the locked commit", []string{"v6.1.0", sha}, "v6.1.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &httpmock.Registry{}
			reg.Register(httpmock.REST("GET", `repos/actions/checkout/tags`),
				httpmock.JSONResponse(httpmock.TagListResponse(tt.tags...)))
			report := checks.WorkflowReport{
				Path: ".github/workflows/ci.yml",
				Inventory: []checks.InventoryEntry{{
					Dep:    dep.Dependency{NWO: "actions/checkout", Ref: sha, SHA: sha, Tag: "v6.1.0"},
					File:   ".github/workflows/ci.yml",
					Direct: true,
				}},
				ActionRefs: []parserlock.ActionRef{{Owner: "actions", Repo: "checkout", Ref: sha}},
			}

			opts := PlanOptions{Tagger: tag.NewListerForTest(t, reg), Resolver: tagResolver(t, "actions", "checkout", tt.tags...)}
			result, err := planWorkflow(context.Background(), report, opts, func(string) {})
			require.NoError(t, err)

			require.Len(t, result.entries, 1)
			assert.Equal(t, tt.wantRef, result.entries[0].Ref)
			require.Len(t, result.wplans, 1)
			if tt.wantRef == sha {
				assert.Empty(t, result.wplans[0].Rewrites, "no rewrite to a tag that doesn't point at the commit")
				assert.Empty(t, result.entries[0].AutoFixedRef)
			}
		})
	}
}

// TestPlanRepairsOnlyTheSHAItsRecordedTagPeelsTo covers two workflows that
// record the same tag for different SHAs. Before #174 both were repaired to
// the tag and conflicted (#167). A repair names the commit by its tag, so
// only the SHA the tag points at now is rewritten, even if the tag's history
// contains the other.
func TestPlanRepairsOnlyTheSHAItsRecordedTagPeelsTo(t *testing.T) {
	const firstSHA = "abc1230000000000000000000000000000000000"
	const secondSHA = "def4560000000000000000000000000000000000"
	report := func(path, sha string) checks.WorkflowReport {
		return checks.WorkflowReport{
			Path: path,
			ActionRefs: []parserlock.ActionRef{{
				Owner: "actions", Repo: "checkout", Ref: sha,
			}},
			Inventory: []checks.InventoryEntry{{
				Dep:    dep.Dependency{NWO: "actions/checkout", Ref: sha, SHA: sha, Tag: "v4.2.1"},
				File:   path,
				Direct: true,
			}},
		}
	}

	reg := &httpmock.Registry{}
	reg.Register(httpmock.REST("GET", `repos/actions/checkout/tags`),
		httpmock.JSONResponse(httpmock.TagListResponse("v4.2.1", firstSHA)))
	record, err := Plan(context.Background(), &checks.Report{
		Workflows: []checks.WorkflowReport{
			report(".github/workflows/first.yml", firstSHA),
			report(".github/workflows/second.yml", secondSHA),
		},
	}, PlanOptions{
		Tagger:   tag.NewListerForTest(t, reg),
		Resolver: tagResolver(t, "actions", "checkout", "v4.2.1", firstSHA),
		Pool:     pinpool.New(2, nil),
	})

	require.NoError(t, err)
	require.Len(t, record.Entries, 2)
	assert.Equal(t, "v4.2.1", record.Entries[0].Ref)
	assert.Equal(t, secondSHA, record.Entries[1].Ref)
}

func TestPlanRejectsRepairConflictingWithSymbolicEntry(t *testing.T) {
	const repairedSHA = "abc1230000000000000000000000000000000000"
	const symbolicSHA = "def4560000000000000000000000000000000000"
	repair := checks.WorkflowReport{
		Path: ".github/workflows/repair.yml",
		ActionRefs: []parserlock.ActionRef{{
			Owner: "actions", Repo: "checkout", Ref: repairedSHA,
		}},
		Inventory: []checks.InventoryEntry{{
			Dep:    dep.Dependency{NWO: "actions/checkout", Ref: repairedSHA, SHA: repairedSHA, Tag: "v4.2.1"},
			File:   ".github/workflows/repair.yml",
			Direct: true,
		}},
	}
	symbolic := checks.WorkflowReport{
		Path: ".github/workflows/symbolic.yml",
		Inventory: []checks.InventoryEntry{{
			Dep:    dep.Dependency{NWO: "actions/checkout", Ref: "v4.2.1", SHA: symbolicSHA},
			File:   ".github/workflows/symbolic.yml",
			Direct: true,
		}},
	}

	reg := &httpmock.Registry{}
	reg.Register(httpmock.REST("GET", `repos/actions/checkout/tags`), httpmock.JSONResponse([]any{
		map[string]any{"name": "v4.2.1", "commit": map[string]any{"sha": repairedSHA}},
	}))
	_, err := Plan(context.Background(), &checks.Report{
		Workflows: []checks.WorkflowReport{repair, symbolic},
	}, PlanOptions{
		Tagger:   tag.NewListerForTest(t, reg),
		Resolver: tagResolver(t, "actions", "checkout", "v4.2.1", repairedSHA),
		Pool:     pinpool.New(2, nil),
	})

	require.ErrorContains(t, err, "conflicting planned target actions/checkout@v4.2.1")
}

func TestPlanExcludesLoadFailuresFromCommit(t *testing.T) {
	const sha = "abc1230000000000000000000000000000000000"
	blocked := checks.WorkflowReport{
		Path:       ".github/workflows/broken.yml",
		SkipCommit: true,
		Inventory: []checks.InventoryEntry{{
			Dep:  dep.Dependency{NWO: "actions/checkout", Ref: "v4", SHA: sha},
			File: ".github/workflows/broken.yml",
		}},
	}
	valid := checks.WorkflowReport{Path: ".github/workflows/valid.yml"}

	record, err := Plan(context.Background(), &checks.Report{
		Workflows: []checks.WorkflowReport{blocked, valid},
	}, PlanOptions{Pool: pinpool.New(2, nil)})
	require.NoError(t, err)

	require.Len(t, record.Workflows, 1)
	assert.Equal(t, valid.Path, record.Workflows[0].Path)
	require.Len(t, record.Entries, 1)
	assert.Equal(t, blocked.Path, record.Entries[0].Workflows[0])
}

func TestPlanExcludesBlockingResolverErrorsFromCommit(t *testing.T) {
	record, err := Plan(context.Background(), &checks.Report{
		Workflows: []checks.WorkflowReport{{
			Path:                  ".github/workflows/ci.yml",
			BlockingResolverError: true,
		}},
	}, PlanOptions{Pool: pinpool.New(2, nil)})
	require.NoError(t, err)

	assert.Empty(t, record.Workflows)
}

func TestPlanWorkflow_SelfRepositoryDependencyIsNotRewrittenOnFastPath(t *testing.T) {
	const sha = "abc1230000000000000000000000000000000000"

	reg := &httpmock.Registry{}
	reg.Register(
		httpmock.REST("GET", `repos/actions/checkout/tags`),
		httpmock.JSONResponse([]any{
			map[string]any{"name": "v4", "commit": map[string]any{"sha": sha}},
			map[string]any{"name": "v4.2.1", "commit": map[string]any{"sha": sha}},
		}),
	)

	wr := checks.WorkflowReport{
		Path: ".github/workflows/ci.yml",
		Findings: []checks.Finding{{
			Category:   checks.SelfRepositoryAction,
			Severity:   checks.SeverityInfo,
			Confidence: checks.ConfidenceHigh,
		}},
		ActionRefs: []parserlock.ActionRef{
			{Owner: "actions", Repo: "checkout", Ref: "v4"},
		},
		RewriteRefs: []parserlock.ActionRef{},
		Inventory: []checks.InventoryEntry{{
			Dep:    dep.Dependency{NWO: "actions/checkout", Ref: "v4", SHA: sha},
			File:   ".github/workflows/ci.yml",
			Direct: true,
		}},
	}

	result, err := planWorkflow(context.Background(), wr, PlanOptions{
		Tagger: tag.NewListerForTest(t, reg),
	}, func(string) {})
	require.NoError(t, err)

	require.Len(t, result.entries, 1)
	assert.Equal(t, "v4", result.entries[0].Ref)
	require.Len(t, result.wplans, 1)
	assert.Empty(t, result.wplans[0].Rewrites)
}

func TestPlanWorkflow_InvalidSelfRepositoryRefDoesNotMutateWorkflow(t *testing.T) {
	wr := checks.WorkflowReport{
		Path: ".github/workflows/ci.yml",
		Findings: []checks.Finding{{
			Category:   checks.InvalidSelfRepositoryRef,
			Severity:   checks.SeverityError,
			Confidence: checks.ConfidenceHigh,
		}},
		ActionRefs: []parserlock.ActionRef{
			{Owner: "actions", Repo: "checkout", Ref: "v4"},
		},
		RewriteRefs: []parserlock.ActionRef{
			{Owner: "actions", Repo: "checkout", Ref: "v4"},
		},
	}

	result, err := planWorkflow(context.Background(), wr, PlanOptions{}, func(string) {})
	require.NoError(t, err)
	assert.Empty(t, result.entries)
	assert.Empty(t, result.wplans)
}

// TestNoNarrow_BareSHA exercises bare-SHA narrowing through the full slow path
// (Resolver + ReverseLookup + Tagger), confirming that --no-narrow protects the
// SHA from rewriting and that the default path still narrows it to a tag.
func TestNoNarrow_BareSHA(t *testing.T) {
	const (
		sha         = "b6e2e70617bc3265edd6dab6c906732b2f1ae151"
		ancestorSHA = "09f2f74827fd0000000000000000000000000000"
	)

	// The report has a Finding so NeedsAttention() is true and the slow path runs.
	newSlowPathFixtures := func(t *testing.T) (*resolve.Resolver, *tag.Lister, checks.WorkflowReport, *httpmock.Registry) {
		t.Helper()
		reg := &httpmock.Registry{}
		httpmock.NoTagsNamed(reg, "actions", "checkout")

		// GraphQL: resolve the bare-SHA ref to itself.
		reg.Register(
			httpmock.GraphQLForRepo("actions", "checkout"),
			httpmock.JSONResponse(map[string]any{
				"data": map[string]any{
					"a0": map[string]any{
						"nameWithOwner": "actions/checkout",
						"object": map[string]any{
							"oid":  sha,
							"file": map[string]any{"object": map[string]any{"text": "name: Checkout\nruns:\n  using: node20\n"}},
						},
					},
				},
			}),
		)

		reg.Register(
			httpmock.REST("GET", `repos/actions/checkout/branches`),
			httpmock.JSONResponse(httpmock.BranchListResponse("main", sha)),
		)
		reg.Register(
			httpmock.REST("GET", `repos/actions/checkout/tags`),
			httpmock.JSONResponse(httpmock.TagListResponse(
				"v21", sha,
				"v3.1.4", ancestorSHA,
			)),
		)

		pool := pinpool.New(2, nil)
		resolver, err := resolve.New("github.com", pool, resolve.WithTransport(reg))
		require.NoError(t, err)

		tagger := tag.NewListerForTest(t, reg)

		wr := checks.WorkflowReport{
			Path: ".github/workflows/ci.yml",
			Findings: []checks.Finding{{
				ActionRef:  &parserlock.ActionRef{Owner: "actions", Repo: "checkout", Ref: sha},
				Category:   "unpinned",
				Severity:   checks.SeverityWarning,
				Confidence: checks.ConfidenceHigh,
			}},
			ActionRefs: []parserlock.ActionRef{
				{Owner: "actions", Repo: "checkout", Ref: sha},
			},
		}

		return resolver, tagger, wr, reg
	}

	t.Run("no-narrow preserves bare SHA through ReverseLookup", func(t *testing.T) {
		resolver, tagger, wr, _ := newSlowPathFixtures(t)

		opts := PlanOptions{
			Resolver: resolver,
			Tagger:   tagger,
			Pool:     pinpool.New(2, nil),
			NoNarrow: true,
		}

		result, err := planWorkflow(context.Background(), wr, opts, func(string) {})
		require.NoError(t, err)

		var pinned []Entry
		for _, e := range result.entries {
			if e.Resolution == Pinned {
				pinned = append(pinned, e)
			}
		}
		require.Len(t, pinned, 1, "expected exactly one pinned entry")
		assert.Equal(t, sha, pinned[0].Ref, "bare SHA must survive both narrowDirectDeps and ReverseLookup")
		assert.Empty(t, pinned[0].AutoFixedRef, "no auto-fix should be recorded")
		require.Len(t, result.wplans, 1)
		assert.Empty(t, result.wplans[0].Rewrites, "no workflow rewrite when --no-narrow")
	})

	t.Run("default narrows bare SHA to exact major tag", func(t *testing.T) {
		resolver, tagger, wr, _ := newSlowPathFixtures(t)

		opts := PlanOptions{
			Resolver: resolver,
			Tagger:   tagger,
			Pool:     pinpool.New(2, nil),
			NoNarrow: false,
		}

		result, err := planWorkflow(context.Background(), wr, opts, func(string) {})
		require.NoError(t, err)

		var pinned []Entry
		for _, e := range result.entries {
			if e.Resolution == Pinned {
				pinned = append(pinned, e)
			}
		}
		require.Len(t, pinned, 1, "expected exactly one pinned entry")
		assert.Equal(t, "v21", pinned[0].Ref)
		assert.Equal(t, sha, pinned[0].SHA)
		assert.Equal(t, "v21", pinned[0].Tag)
		require.Len(t, result.wplans, 1)
		assert.Contains(t, result.wplans[0].Rewrites,
			"actions/checkout@"+sha,
			"rewrite map should record the original SHA ref")
	})

}

// TestPlanWorkflow_CrossRefTransitiveClosure verifies that a composite at
// ref "updated" whose action.yml references a sibling subpath at ref "main"
// produces the full transitive closure: the sibling (same NWO, different
// ref) and the sibling's cross-repo transitive dep all appear as entries.
func TestPlanWorkflow_CrossRefTransitiveClosure(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	nestedSHA := "1111111111111111111111111111111111111111"
	simpleSHA := "2222222222222222222222222222222222222222"
	crossSHA := "3333333333333333333333333333333333333333"

	// Depth 0: nested-composite@updated. Its action.yml uses simple-composite@main.
	reg.Register(
		httpmock.GraphQLForRepo("org", "fixtures"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": map[string]any{
					"nameWithOwner": "org/fixtures",
					"object": map[string]any{
						"oid": nestedSHA,
						"file": map[string]any{"object": map[string]any{
							"text": "name: Nested\nruns:\n  using: composite\n  steps:\n    - uses: org/fixtures/simple-composite@main\n",
						}},
					},
				},
			},
		}),
	)
	// Depth 1: simple-composite@main. Its action.yml uses cross/dep@main.
	reg.Register(
		httpmock.GraphQLForRepo("org", "fixtures"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": map[string]any{
					"nameWithOwner": "org/fixtures",
					"object": map[string]any{
						"oid": simpleSHA,
						"file": map[string]any{"object": map[string]any{
							"text": "name: Simple\nruns:\n  using: composite\n  steps:\n    - uses: cross/dep@main\n",
						}},
					},
				},
			},
		}),
	)
	// Depth 2: cross/dep@main — leaf node.
	reg.Register(
		httpmock.GraphQLForRepo("cross", "dep"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": map[string]any{
					"nameWithOwner": "cross/dep",
					"object": map[string]any{
						"oid":  crossSHA,
						"file": map[string]any{"object": map[string]any{"text": "name: Cross\nruns:\n  using: node20\n"}},
					},
				},
			},
		}),
	)

	pool := pinpool.New(2, nil)
	resolver, err := resolve.New("github.com", pool, resolve.WithTransport(reg))
	require.NoError(t, err)

	wr := checks.WorkflowReport{
		Path: ".github/workflows/happy-path.yml",
		Findings: []checks.Finding{
			{
				ActionRef:  &parserlock.ActionRef{Owner: "org", Repo: "fixtures", Path: "nested-composite", Ref: "updated"},
				Category:   "unpinned",
				Severity:   checks.SeverityWarning,
				Confidence: checks.ConfidenceHigh,
			},
		},
		ActionRefs: []parserlock.ActionRef{
			{Owner: "org", Repo: "fixtures", Path: "nested-composite", Ref: "updated"},
		},
	}

	opts := PlanOptions{
		Resolver: resolver,
		Pool:     pool,
	}

	result, err := planWorkflow(context.Background(), wr, opts, func(string) {})
	require.NoError(t, err)

	// Collect all entries by NWO@Ref.
	byKey := make(map[string]Entry, len(result.entries))
	for _, e := range result.entries {
		byKey[e.NWO+"@"+e.Ref] = e
	}

	// 1. org/fixtures@updated (direct, from nested-composite)
	nested, ok := byKey["org/fixtures@updated"]
	require.True(t, ok, "direct nested-composite should be pinned; got keys: %v", keys(byKey))
	assert.True(t, nested.Direct)
	assert.Equal(t, nestedSHA, nested.SHA)

	// 2. org/fixtures@main (transitive, from simple-composite — same NWO, different ref)
	simple, ok := byKey["org/fixtures@main"]
	require.True(t, ok, "transitive simple-composite@main should be pinned; got keys: %v", keys(byKey))
	assert.False(t, simple.Direct)
	assert.Equal(t, simpleSHA, simple.SHA)

	// 3. cross/dep@main (transitive, 2 levels deep — cross-repo)
	cross, ok := byKey["cross/dep@main"]
	require.True(t, ok, "2-levels-deep transitive cross/dep@main should be pinned; got keys: %v", keys(byKey))
	assert.False(t, cross.Direct)
	assert.Equal(t, crossSHA, cross.SHA)
}

func keys(m map[string]Entry) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// tagResolver is a Resolver whose exact tag lookups answer from tags (name,
// commit pairs); every other tag or branch name doesn't exist.
func tagResolver(t *testing.T, owner, repo string, tags ...string) *resolve.Resolver {
	t.Helper()
	reg := &httpmock.Registry{}
	for i := 0; i+1 < len(tags); i += 2 {
		reg.RegisterReusable(httpmock.REST("GET", `(?i)repos/`+owner+`/`+repo+`/git/ref/tags/`+regexp.QuoteMeta(tags[i])+`$`),
			httpmock.JSONResponse(httpmock.GitRefResponse("refs/tags/"+tags[i], tags[i+1])))
	}
	reg.RegisterReusable(httpmock.REST("GET", `(?i)repos/`+owner+`/`+repo+`/git/ref/`), httpmock.StatusResponse(404))
	r, err := resolve.New("github.com", pinpool.New(2, nil), resolve.WithTransport(reg))
	require.NoError(t, err)
	return r
}

func TestRespellRewrites(t *testing.T) {
	upper := "o/a@" + strings.Repeat("A", 40)
	lower := "o/a@" + strings.Repeat("a", 40)
	moved := "n/a@" + strings.Repeat("a", 40)
	tests := map[string]struct {
		planned  map[string]string
		required map[string]string
		want     map[string]string
		wantReq  map[string]string
	}{
		"leaves an unplanned use as written": {
			planned: map[string]string{},
			want:    map[string]string{},
		},
		"applies the planned rewrite to the source spelling": {
			planned: map[string]string{lower: "o/a@v1"},
			want:    map[string]string{lower: "o/a@v1", upper: "o/a@v1"},
		},
		"keys a required rewrite by the source spelling": {
			planned:  map[string]string{lower: moved},
			required: map[string]string{lower: moved},
			want:     map[string]string{lower: moved, upper: moved},
			wantReq:  map[string]string{upper: moved},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			wp := WorkflowPlan{Rewrites: tt.planned, RequiredRewrites: tt.required}
			respellRewrites(&wp, map[string]string{upper: lower})
			assert.Equal(t, tt.want, wp.Rewrites)
			assert.Equal(t, tt.wantReq, wp.RequiredRewrites)
		})
	}
}

func TestMergeMakesCycle(t *testing.T) {
	for name, tc := range map[string]struct {
		pm   dep.ParentMap
		want bool
	}{
		"direct edge only becomes a dropped self-edge": {
			pm: dep.ParentMap{"o/kit@v1.2.3": {"o/kit@v1"}},
		},
		"path through another entry": {
			pm:   dep.ParentMap{"o/mid@v2": {"o/kit@v1"}, "o/kit@v1.2.3": {"o/mid@v2"}},
			want: true,
		},
		"path the other way": {
			pm:   dep.ParentMap{"o/mid@v2": {"o/kit@v1.2.3"}, "o/kit@v1": {"o/mid@v2"}},
			want: true,
		},
		"owner case differs": {
			pm:   dep.ParentMap{"o/mid@v2": {"O/Kit@v1"}, "o/kit@v1.2.3": {"o/mid@v2"}},
			want: true,
		},
		"unrelated entries": {
			pm: dep.ParentMap{"o/mid@v2": {"o/kit@v1"}, "o/leaf@v1": {"o/mid@v2"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, mergeMakesCycle(tc.pm, "o/kit@v1", "o/kit@v1.2.3"))
		})
	}
}

func TestPlanWorkflow_CooldownHoldsBackFreshFloatingRef(t *testing.T) {
	const (
		freshSHA = "1111111111111111111111111111111111111111"
		oldSHA   = "3333333333333333333333333333333333333333"
	)
	daysAgo := func(d int) string { return time.Now().Add(-time.Duration(d) * 24 * time.Hour).Format(time.RFC3339) }

	plan := func(t *testing.T, noNarrow, heldBackHasAction bool, store *lockfile.State) (planResult, []string) {
		t.Helper()
		reg := &httpmock.Registry{}
		var queried []string
		reg.RegisterReusable(
			httpmock.GraphQLForRepo("actions", "setup-go"),
			func(req *http.Request) (*http.Response, error) {
				var payload struct {
					Query     string         `json:"query"`
					Variables map[string]any `json:"variables"`
				}
				if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
					return nil, err
				}
				queried = append(queried, payload.Query+fmt.Sprint(payload.Variables))
				sha, file := freshSHA, `{"object":{"text":"runs:\n  using: node20\n"}}`
				if strings.HasPrefix(fmt.Sprint(payload.Variables["expr0"]), "v4.1.0") {
					sha = oldSHA
					if !heldBackHasAction {
						file = "null"
					}
				}
				body := `{"data":{"a0":{"nameWithOwner":"actions/setup-go","object":{"oid":"` + sha + `","file":` + file + `}}}}`
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			},
		)
		reg.RegisterReusable(httpmock.REST("GET", `repos/actions/setup-go/tags`),
			httpmock.JSONResponse(httpmock.TagListResponse("v4", freshSHA, "v4.3.0", freshSHA, "v4.1.0", oldSHA)))
		reg.RegisterReusable(httpmock.REST("GET", `repos/actions/setup-go/releases`),
			httpmock.JSONResponse([]map[string]any{
				{"tag_name": "v4.3.0", "published_at": daysAgo(1)},
				{"tag_name": "v4.1.0", "published_at": daysAgo(30)},
			}))

		resolver, err := resolve.New("github.com", pinpool.New(2, nil), resolve.WithTransport(reg))
		require.NoError(t, err)
		ref := parserlock.ActionRef{Owner: "actions", Repo: "setup-go", Ref: "v4"}
		wr := checks.WorkflowReport{
			Path: ".github/workflows/ci.yml",
			Findings: []checks.Finding{{
				ActionRef: &ref, Category: "unpinned",
				Severity: checks.SeverityWarning, Confidence: checks.ConfidenceHigh,
			}},
			ActionRefs: []parserlock.ActionRef{ref},
		}
		result, err := planWorkflow(context.Background(), wr, PlanOptions{
			Resolver: resolver,
			Tagger:   tag.NewListerForTest(t, reg),
			Pool:     pinpool.New(2, nil),
			NoNarrow: noNarrow,
			Cooldown: tag.CooldownConfig{DefaultDays: 7},
			Store:    store,
			// An empty retained set: no lockfile entry is kept by this run.
			retainedLockTargets: map[string]bool{},
		}, func(string) {})
		require.NoError(t, err)
		return result, queried
	}

	t.Run("pins the newest release older than the cooldown", func(t *testing.T) {
		result, queried := plan(t, false, true, nil)

		require.Len(t, result.wplans, 1)
		assert.Equal(t, map[string]string{"actions/setup-go@v4": "actions/setup-go@v4.1.0"}, result.wplans[0].Rewrites)
		require.Len(t, result.entries, 1)
		assert.Equal(t, "v4.1.0", result.entries[0].Ref)
		assert.Equal(t, oldSHA, result.entries[0].SHA)
		require.NotEmpty(t, queried)
		for _, q := range queried {
			assert.Contains(t, q, "v4.1.0", "resolution must fetch the held-back release")
		}
	})

	t.Run("keeps the newest release when the held-back one lacks the action", func(t *testing.T) {
		result, _ := plan(t, false, false, nil)

		require.Len(t, result.wplans, 1)
		assert.Equal(t, map[string]string{"actions/setup-go@v4": "actions/setup-go@v4.3.0"}, result.wplans[0].Rewrites)
		require.Len(t, result.entries, 1)
		assert.Equal(t, freshSHA, result.entries[0].SHA)
	})

	t.Run("keeps the newest release when an unused lock entry disagrees with the held-back tag", func(t *testing.T) {
		store, err := lockfile.LoadState(t.TempDir(), fakeMeta{})
		require.NoError(t, err)
		forged := dep.Dependency{NWO: "actions/setup-go", Ref: "v4.1.0", SHA: "4444444444444444444444444444444444444444", HashAlgo: "sha1"}
		require.NoError(t, store.Set(context.Background(), "gone.yml",
			[]dep.Dependency{forged}, nil, map[string]bool{forged.Key(): true}))

		result, _ := plan(t, false, true, store)

		require.Len(t, result.wplans, 1)
		assert.Equal(t, map[string]string{"actions/setup-go@v4": "actions/setup-go@v4.3.0"}, result.wplans[0].Rewrites)
		require.Len(t, result.entries, 1)
		assert.Equal(t, freshSHA, result.entries[0].SHA)
	})

	t.Run("no-narrow keeps the floating ref", func(t *testing.T) {
		result, queried := plan(t, true, true, nil)

		require.Len(t, result.wplans, 1)
		assert.Empty(t, result.wplans[0].Rewrites)
		require.NotEmpty(t, queried)
		assert.NotContains(t, queried[0], "v4.1.0")
	})
}

func TestCooledRefsAddRewrites_RenameTransfer(t *testing.T) {
	floating := parserlock.ActionRef{Owner: "old", Repo: "tool", Ref: "v4"}
	exact := parserlock.ActionRef{Owner: "old", Repo: "tool", Ref: "v4.1.0"}
	cooled := cooledRefs{"old/tool@v4": "v4.1.0"}

	t.Run("floating ref follows the renamed held-back release", func(t *testing.T) {
		rewrites := map[string]string{"old/tool@v4.1.0": "new/tool@v4.1.0"}
		required := map[string]string{"old/tool@v4.1.0": "new/tool@v4.1.0"}

		cooled.addRewrites([]parserlock.ActionRef{floating}, rewrites, required)

		assert.Equal(t, map[string]string{"old/tool@v4": "new/tool@v4.1.0"}, rewrites)
		assert.Equal(t, map[string]string{"old/tool@v4": "new/tool@v4.1.0"}, required)
	})

	t.Run("literal held-back ref keeps its own rename", func(t *testing.T) {
		rewrites := map[string]string{"old/tool@v4.1.0": "new/tool@v4.1.0"}
		required := map[string]string{"old/tool@v4.1.0": "new/tool@v4.1.0"}

		cooled.addRewrites([]parserlock.ActionRef{floating, exact}, rewrites, required)

		want := map[string]string{"old/tool@v4": "new/tool@v4.1.0", "old/tool@v4.1.0": "new/tool@v4.1.0"}
		assert.Equal(t, want, rewrites)
		assert.Equal(t, want, required)
	})
}
