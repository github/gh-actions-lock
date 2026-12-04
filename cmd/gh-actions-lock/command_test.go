package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	parserlock "github.com/github/actions-lockfile/go/pkg/lockfile"
	"github.com/github/gh-actions-lock/cmd/gh-actions-lock/format"
	"github.com/github/gh-actions-lock/internal/ghapi/httpmock"
	"github.com/github/gh-actions-lock/internal/pinpool"
	"github.com/github/gh-actions-lock/internal/profile"
	"github.com/github/gh-actions-lock/internal/resolve"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckCommand_HelpExplainsHostAndAuthOverrides(t *testing.T) {
	cmd := newRootCmd(nil)
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--help"})
	require.NoError(t, cmd.Execute())
	for _, text := range []string{
		"Host selection: --hostname, then GH_HOST",
		"GH_REPO or a remote on a host known to gh",
		"GH_TOKEN takes precedence over GITHUB_TOKEN",
		"GitHub Enterprise Server (GHES) is not supported.",
		"--hostname selects the host; it does not override token variables.",
		"env -u GH_TOKEN -u GITHUB_TOKEN gh auth status --hostname TENANT.ghe.com",
	} {
		assert.Contains(t, out.String(), text)
	}
}

func TestCheckCommand_JSONWithHTTPMocks(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	reg.Register(
		httpmock.GraphQLForRepo("actions", "checkout"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/checkout", "de0fac2e4500dabe0009e67214ff5f5447ce83dd", nodeActionYAML),
			},
		}),
	)
	reg.Register(
		httpmock.GraphQLForRepo("actions", "setup-go"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/setup-go", "4a3601121dd01d1626a1e23e37211e3254c1c06c", nodeActionYAML),
			},
		}),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
      - uses: actions/setup-go@v6
`,
		"actions/checkout@v6=sha1-de0fac2e4500dabe0009e67214ff5f5447ce83dd",
		"actions/setup-go@v6=sha1-4a3601121dd01d1626a1e23e37211e3254c1c06c",
	)

	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-fix", "--json=valid,findings", workflowPath,
	)
	require.NoError(t, err)

	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	assert.True(t, payload.Valid)
	assert.Empty(t, payload.Findings)
}

func TestCheck_BareSHAUsesExactMajorTagAndVerifiesLocally(t *testing.T) {
	const (
		sha         = "b6e2e70617bc3265edd6dab6c906732b2f1ae151"
		ancestorSHA = "09f2f74827fd0000000000000000000000000000"
	)

	reg := &httpmock.Registry{}

	httpmock.NoTagsNamed(reg, "dawidd6", "action-download-artifact")
	reg.Register(httpmock.REST("GET", `^/repos/dawidd6/action-download-artifact/git/ref/heads/v21$`), httpmock.StatusResponse(http.StatusNotFound))
	reg.Register(
		httpmock.GraphQLForRepo("dawidd6", "action-download-artifact"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("dawidd6/action-download-artifact", sha, nodeActionYAML),
			},
		}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-download-artifact$`),
		httpmock.JSONResponse(map[string]any{
			"default_branch": "main",
			"id":             2,
			"owner":          map[string]any{"id": 1},
		}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-download-artifact/git/ref/heads/main`),
		httpmock.JSONResponse(map[string]any{
			"ref": "refs/heads/main", "object": map[string]any{"sha": sha, "type": "commit"},
		}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-download-artifact/tags`),
		httpmock.JSONResponse(httpmock.TagListResponse(
			"v21", sha,
			"v3.1.4", ancestorSHA,
		)),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-download-artifact/releases`),
		httpmock.JSONResponse([]map[string]any{}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-download-artifact/compare/09f2f74827fd0000000000000000000000000000\.\.\.b6e2e70617bc3265edd6dab6c906732b2f1ae151`),
		httpmock.JSONResponse(httpmock.CompareAncestorResponse(ancestorSHA)),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: dawidd6/action-download-artifact@b6e2e70617bc3265edd6dab6c906732b2f1ae151
`)

	_, _, err := runCommandWithHTTP(t, reg, workflowPath)
	require.NoError(t, err)

	workflow, err := os.ReadFile(workflowPath)
	require.NoError(t, err)
	assert.Contains(t, string(workflow), "dawidd6/action-download-artifact@v21")
	assert.NotContains(t, string(workflow), "@v3.1.4")

	lock := readTempLockfilePins(t)
	assert.Contains(t, lock, "'dawidd6/action-download-artifact@v21':")
	assert.Contains(t, lock, "ref: 'v21'")
	assert.Contains(t, lock, "commit: 'sha1-"+sha+"'")
	assert.NotContains(t, lock, "v3.1.4")

	_, _, err = runCommandWithHTTP(t, &httpmock.Registry{}, "--verify-local", workflowPath)
	require.NoError(t, err)
}

func TestCheck_ChangedTagAtSameCommitRekeysAndVerifiesLocally(t *testing.T) {
	const sha = "94de994a9f6fffee200243214e17002e2920bb59"

	reg := &httpmock.Registry{}
	reg.Register(
		httpmock.GraphQLForRepo("dawidd6", "action-send-mail"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("dawidd6/action-send-mail", sha, nodeActionYAML),
			},
		}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-send-mail/tags`),
		httpmock.JSONResponse(httpmock.TagListResponse("v18", sha, "v3.12.0", sha)),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-send-mail/releases`),
		httpmock.JSONResponse([]map[string]any{}),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: dawidd6/action-send-mail@v18
`, "dawidd6/action-send-mail@v3.12.0=sha1-"+sha)

	_, _, err := runCommandWithHTTP(t, reg, workflowPath)
	require.NoError(t, err)

	lock := readTempLockfilePins(t)
	assert.Contains(t, lock, "'dawidd6/action-send-mail@v18':")
	assert.Contains(t, lock, "ref: 'v18'")
	assert.Contains(t, lock, "commit: 'sha1-"+sha+"'")
	assert.NotContains(t, lock, "v3.12.0")

	_, _, err = runCommandWithHTTP(t, &httpmock.Registry{}, "--verify-local", workflowPath)
	require.NoError(t, err)
}

const nodeActionYAML = "name: Test Action\nruns:\n  using: node20\n"

func testRepoResponse(nameWithOwner, oid, actionYAML string) map[string]any {
	return map[string]any{
		"nameWithOwner": nameWithOwner,
		// commit, tag and head answer the parity query from the same fixture.
		"commit":  map[string]any{"oid": oid},
		"tag":     map[string]any{"oid": oid},
		"tagRef":  map[string]any{"oid": oid},
		"head":    map[string]any{"oid": oid},
		"headRef": map[string]any{"oid": oid},
		"object": map[string]any{
			"oid": oid,
			"file": map[string]any{
				"object": map[string]any{
					"text": actionYAML,
				},
			},
			"fileYaml": nil,
		},
	}
}

// compareAhead answers a Compare API request as if head descends from base.
func compareAhead(req *http.Request) (*http.Response, error) {
	base, _, _ := strings.Cut(path.Base(req.URL.Path), "...")
	return httpmock.JSONResponse(map[string]any{"status": "ahead", "merge_base_commit": map[string]any{"sha": base}})(req)
}

// registerParity stubs one parity query that reports every pin intact, and
// answers locked-manifest reads with node actions.
func registerParity(reg *httpmock.Registry) {
	reg.Register(httpmock.GraphQL(`commit: object\(oid`), parityOK)
	registerLockedManifests(reg, nil)
}

// lockedManifestRead matches a GraphQL read of locked manifests at their
// commits.
func lockedManifestRead(req *http.Request) bool {
	return req.Method == http.MethodPost && profile.GraphQLLabel(req.Context()) == "manifests"
}

// registerLockedManifests answers locked-manifest reads from manifests,
// keyed by owner/repo[/path]; any other action is a node action. It
// returns the number of requests served.
func registerLockedManifests(reg *httpmock.Registry, manifests map[string]string) *atomic.Int64 {
	var reads atomic.Int64
	respond := actionFiles(manifests, nil)
	reg.RegisterReusable(lockedManifestRead, func(req *http.Request) (*http.Response, error) {
		reads.Add(1)
		return respond(req)
	})
	return &reads
}

// Manifests that stand for an action with only a Dockerfile, and for a
// commit the repository no longer has.
const (
	dockerfileOnly = "FROM alpine"
	missingCommit  = "missing commit"
)

// actionFiles answers action-file reads from manifests. A ref that is not a
// full SHA resolves to commits[owner/repo].
func actionFiles(manifests, commits map[string]string) httpmock.Responder {
	return func(req *http.Request) (*http.Response, error) {
		var body struct {
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
		data := map[string]any{}
		for i := 0; ; i++ {
			owner, ok := body.Variables[fmt.Sprintf("owner%d", i)].(string)
			if !ok {
				break
			}
			nwo := owner + "/" + body.Variables[fmt.Sprintf("name%d", i)].(string)
			name := nwo
			if yml := body.Variables[fmt.Sprintf("yml%d", i)].(string); yml != "action.yml" {
				name += "/" + strings.TrimSuffix(yml, "/action.yml")
			}
			text, ok := manifests[name]
			if !ok {
				text = nodeActionYAML
			}
			sha := strings.TrimSuffix(body.Variables[fmt.Sprintf("expr%d", i)].(string), "^{commit}")
			if !parserlock.IsFullSha(sha) {
				sha = commits[nwo]
			}
			resp := testRepoResponse(nwo, sha, text)
			switch text {
			case dockerfileOnly:
				resp["object"] = map[string]any{"oid": sha, "dockerfile": map[string]any{"oid": sha}}
			case missingCommit:
				resp["object"] = nil
			}
			data[fmt.Sprintf("a%d", i)] = resp
		}
		return httpmock.JSONResponse(map[string]any{"data": data})(req)
	}
}

// registerLockedManifestsREST answers the REST-only reads of a manifest at
// a full SHA: the commit lookup, then a node action's action.yml.
func registerLockedManifestsREST(reg *httpmock.Registry) {
	reg.RegisterReusable(httpmock.REST("GET", `/commits/[0-9a-f]{40}$`), func(req *http.Request) (*http.Response, error) {
		return httpmock.JSONResponse(map[string]any{"sha": req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]})(req)
	})
	reg.RegisterReusable(httpmock.RESTWithQuery("GET", `/contents/(.+/)?action\.yml$`, "ref="), func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(nodeActionYAML)), Header: http.Header{}}, nil
	})
}

// parityOK answers a parity query as if every locked pin still matches.
func parityOK(req *http.Request) (*http.Response, error) {
	var body struct {
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	data := map[string]any{}
	for i := 0; ; i++ {
		owner, ok := body.Variables[fmt.Sprintf("owner%d", i)].(string)
		if !ok {
			break
		}
		oid := map[string]any{"oid": body.Variables[fmt.Sprintf("oid%d", i)]}
		data[fmt.Sprintf("a%d", i)] = map[string]any{
			"nameWithOwner": owner + "/" + body.Variables[fmt.Sprintf("name%d", i)].(string),
			"commit":        oid,
			"tag":           oid,
			"tagRef":        oid,
			"head":          oid,
			"headRef":       oid,
		}
	}
	return httpmock.JSONResponse(map[string]any{"data": data})(req)
}

// parityOKWithIDs answers like parityOK, with each repository's databaseId
// taken from ids (by repository name), as the API returns it; a repair
// candidate's identity proof needs it.
func parityOKWithIDs(ids map[string]int) httpmock.Responder {
	return func(req *http.Request) (*http.Response, error) {
		resp, err := parityOK(req)
		if err != nil {
			return nil, err
		}
		var body map[string]map[string]map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return nil, err
		}
		for _, repo := range body["data"] {
			nwo, _ := repo["nameWithOwner"].(string)
			_, name, _ := strings.Cut(nwo, "/")
			repo["databaseId"] = ids[name]
		}
		return httpmock.JSONResponse(body)(req)
	}
}

// rawTransport opts a test transport out of parityFallback, for tests whose
// parity query must itself fail at the transport.
type rawTransport interface{ raw() }

// parityFallback answers parity queries and locked-manifest reads the test
// did not stub as intact, since both fail closed when unanswered.
type parityFallback struct{ rt http.RoundTripper }

func (p parityFallback) RoundTrip(req *http.Request) (*http.Response, error) {
	fallback := httpmock.Responder(parityOK)
	switch {
	case req.Body == nil:
		return p.rt.RoundTrip(req)
	case lockedManifestRead(req):
		fallback = actionFiles(nil, nil)
	case !httpmock.GraphQL(`commit: object\(oid`)(req):
		return p.rt.RoundTrip(req)
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	if resp, err := p.rt.RoundTrip(req); err == nil {
		return resp, nil
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	return fallback(req)
}

// writeTempWorkflow writes a workflow YAML body to a scratch repo at
// .github/workflows/workflow.yml and (if pins are provided) materializes the
// detached lockfile at .github/workflows/actions.lock. The fixture body must
// NOT carry an embedded `dependencies:` block — pin metadata lives in the
// detached lockfile per the per-repo dependency-pinning architecture.
// Returns the relative workflow path; the test's working directory is
// chdir'd to the scratch repo.
func writeTempWorkflow(t *testing.T, body string, pins ...string) string {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))

	body = strings.TrimSpace(body) + "\n"
	if strings.Contains(body, "\ndependencies:") {
		t.Fatalf("writeTempWorkflow: workflow body contains embedded `dependencies:` block; pass pins as the variadic argument instead")
	}

	wfRel := filepath.Join(".github", "workflows", "workflow.yml")
	wfPath := filepath.Join(dir, wfRel)
	require.NoError(t, os.WriteFile(wfPath, []byte(body), 0o600))

	if len(pins) > 0 {
		writeTempLockfile(t, dir, "workflow.yml", pins)
	}

	t.Chdir(dir)
	return filepath.ToSlash(wfRel)
}

// writeTempLockfile writes a v0.0.1 actions.lock fixture covering the given
// workflow file. Owner/repo IDs are stubbed; the read path doesn't validate
// them. All user-supplied scalars are single-quoted to mirror the
// production emitter (see internal/lockfile/store.go::marshalDeterministic).
// writeTempLockfile writes a minimal lockfile for the given pins. Each
// pinString has the form "owner/repo@ref" (the v0.0.2 pin key format).
// A synthetic commit hash is generated from the pin key for each entry.
// The ref field in each action body matches the pin key's ref. Overrides
// can pass "owner/repo@ref=sha1-hex" to supply an explicit commit, and
// "owner/repo@ref=sha1-hex=ref" to record a different ref (a full-SHA key
// must record the tag or branch its commit came from).
func writeTempLockfile(t *testing.T, repoDir, wfName string, pinStrings []string) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("version: '" + parserlock.Version + "'\ndependencies:\n")
	for _, raw := range pinStrings {
		key, commit, _ := strings.Cut(raw, "=")
		commit, ref, _ := strings.Cut(commit, "=")
		pin, ok := parserlock.ParsePin(key)
		if !ok {
			t.Fatalf("writeTempLockfile: invalid pin %q", key)
		}
		ref = cmp.Or(ref, pin.Ref)
		if commit == "" {
			// Generate deterministic fake commit from pin key.
			commit = "sha1-" + strings.Repeat(string("abcdef0123456789"[len(key)%16]), 40)
		}
		sb.WriteString("  '" + key + "':\n    ref: '" + ref + "'\n    commit: '" + commit + "'\n    owner_id: 1\n    repo_id: 1\n")
	}
	sb.WriteString("workflows:\n  '.github/workflows/" + wfName + "':\n")
	for _, raw := range pinStrings {
		key := raw
		if idx := strings.Index(raw, "="); idx >= 0 {
			key = raw[:idx]
		}
		sb.WriteString("    - '" + key + "'\n")
	}
	p := filepath.Join(repoDir, ".github", "workflows", "actions.lock")
	require.NoError(t, os.WriteFile(p, []byte(sb.String()), 0o600))
}

// readTempLockfilePins returns the raw pin strings from the actions.lock file
// in the current working directory. Useful for assertions in write/upgrade
// tests that previously inspected the workflow YAML directly.
func readTempLockfilePins(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(".github", "workflows", "actions.lock"))
	require.NoError(t, err)
	return string(b)
}

func runCommandWithHTTP(t *testing.T, rt http.RoundTripper, args ...string) (string, string, error) {
	t.Helper()
	return runCommandWithHTTPContext(t, context.Background(), rt, args...)
}

func runCommandWithHTTPContext(t *testing.T, ctx context.Context, rt http.RoundTripper, args ...string) (string, string, error) {
	t.Helper()

	stdoutR, stdoutW, err := os.Pipe()
	require.NoError(t, err)
	stderrR, stderrW, err := os.Pipe()
	require.NoError(t, err)

	// Drain while the command runs: a pipe buffers only a few KB on Windows,
	// so a large JSON payload would otherwise block the writer forever.
	drain := func(r io.Reader) <-chan []byte {
		ch := make(chan []byte, 1)
		go func() {
			b, _ := io.ReadAll(r)
			ch <- b
		}()
		return ch
	}
	stdoutCh, stderrCh := drain(stdoutR), drain(stderrR)

	var tr http.RoundTripper = parityFallback{rt}
	if _, ok := rt.(rawTransport); ok {
		tr = rt
	}
	newResolver := func(hostname string, pool *pinpool.Pool) (*resolve.Resolver, error) {
		return resolve.New(hostname, pool, resolve.WithTransport(tr))
	}

	cmd := newRootCmd(newResolver)
	cmd.SetOut(stdoutW)
	cmd.SetErr(stderrW)
	cmd.SetArgs(args)
	runErr := cmd.ExecuteContext(ctx)

	_ = stdoutW.Close()
	_ = stderrW.Close()

	return string(<-stdoutCh), string(<-stderrCh), runErr
}

// ==========================================================================
// Supply Chain Attack Reachability Tests
//
// These tests model real-world attacks where tag mutation or fork-network
// injection was used to compromise GitHub Actions. The reachability check
// should catch cases where a pinned SHA exists in the GitHub fork network
// but is NOT on the canonical repository's ref lineage.
//
// References:
//   - tj-actions/changed-files (CVE-2025-30066): tag v44 pointed to malicious commit from fork
//   - reviewdog/action-setup: tag mutation via compromised PAT
//   - xygeni/xygeni-action: C2 reverse shell backdoor via tag poisoning
//   - aquasecurity/trivy-action: scanner-to-stealer tag manipulation
// ==========================================================================

// TestCheck_TjActionsChangedFiles_TagMutationAttack models the March 2025
// tj-actions/changed-files attack (CVE-2025-30066) where attackers
// compromised a maintainer PAT and force-pushed tag v44 to a malicious
// commit. The malicious commit is NOT reachable from the legitimate tag.
// TestCheck_TamperedAndUnreachable verifies that when a pinned SHA differs
// from live resolution AND the old SHA is unreachable, both errors are reported.
// TestCheck_Reachable verifies the happy path: pinned SHA matches live
// resolution and is reachable — validation passes with no errors or warnings.
func TestCheck_Reachable(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	sha := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

	reg.Register(
		httpmock.GraphQLForRepo("example", "action"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("example/action", sha, nodeActionYAML),
			},
		}),
	)
	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: example/action@v1
`,
		"example/action@v1=sha1-"+sha,
	)

	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-fix", "--json=valid,findings", workflowPath,
	)
	require.NoError(t, err)

	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	assert.True(t, payload.Valid)
	assert.Empty(t, payload.Findings)
}

// ==========================================================================
// Lockfile Forgery Detection Tests
//
// These tests verify that the ancestry check promotes ref-moved to
// unreachable-pin when the pinned SHA is not an ancestor of the live SHA.
// This detects cases where someone manually injected a SHA into the lockfile
// that was never part of the ref's legitimate history.
// ==========================================================================

// TestCheck_UnreachablePin_NotAncestor verifies that when the Compare API
// shows the pinned SHA is NOT an ancestor of the live SHA, the finding is
// promoted from ref-moved to unreachable-pin.
func TestCheck_UnreachablePin_NotAncestor(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	pinnedSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	liveSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	// GraphQL resolution returns the live SHA (different from pinned).
	reg.Register(
		httpmock.GraphQLForRepo("example", "action"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("example/action", liveSHA, nodeActionYAML),
			},
		}),
	)

	// Compare API: merge_base ≠ pinnedSHA → not an ancestor.
	reg.Register(
		httpmock.REST("GET", "repos/example/action/compare/"),
		httpmock.JSONResponse(map[string]any{
			"status": "diverged",
			"merge_base_commit": map[string]any{
				"sha": "cccccccccccccccccccccccccccccccccccccccc",
			},
		}),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: example/action@v1
`,
		"example/action@v1=sha1-"+pinnedSHA,
	)

	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-fix", "--json=valid,findings", workflowPath,
	)
	require.ErrorIs(t, err, errSilent, "JSON mode should exit non-zero for forgery findings")

	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	assert.False(t, payload.Valid)

	categories := map[string]bool{}
	for _, f := range payload.Findings {
		categories[f.Category] = true
	}
	assert.True(t, categories["unreachable-pin"], "should detect lockfile forgery: %+v", payload.Findings)
	assert.False(t, categories["ref-moved"], "should NOT have ref-moved (promoted to forgery): %+v", payload.Findings)
}

// TestCheck_UnreachablePin_LegitAncestor verifies that when the Compare API
// confirms the pinned SHA IS an ancestor of the live SHA, the finding stays
// as ref-moved (legitimate tag movement, not forgery).
func TestCheck_UnreachablePin_LegitAncestor(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	pinnedSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	liveSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	reg.Register(
		httpmock.GraphQLForRepo("example", "action"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("example/action", liveSHA, nodeActionYAML),
			},
		}),
	)

	// Compare API: merge_base == pinnedSHA → legitimate ancestor.
	reg.Register(
		httpmock.REST("GET", "repos/example/action/compare/"),
		httpmock.JSONResponse(map[string]any{
			"status": "ahead",
			"merge_base_commit": map[string]any{
				"sha": pinnedSHA,
			},
		}),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: example/action@v1
`,
		"example/action@v1=sha1-"+pinnedSHA,
	)

	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-fix", "--json=valid,findings", workflowPath,
	)
	require.NoError(t, err, "ref-moved is a warning, should not error")

	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	assert.True(t, payload.Valid, "ref-moved is a warning, workflow is still valid")

	categories := map[string]bool{}
	for _, f := range payload.Findings {
		categories[f.Category] = true
	}
	assert.True(t, categories["ref-moved"], "should keep as ref-moved for legit ancestor: %+v", payload.Findings)
	assert.False(t, categories["unreachable-pin"], "should NOT have unreachable-pin: %+v", payload.Findings)
}

// TestCheck_UnreachablePin_RateLimited verifies that when the ancestry
// check is rate-limited, the pin blocks as a retryable error — not ref-moved
// (which would imply a benign-but-known move) and not unreachable-pin
// (which requires an authoritative not-ancestor answer).
func TestCheck_UnreachablePin_RateLimited(t *testing.T) {
	reg := &httpmock.Registry{}

	pinnedSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	liveSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	reg.Register(httpmock.GraphQL(`commit: object\(oid`), httpmock.JSONResponse(map[string]any{
		"data": map[string]any{
			"a0": map[string]any{"nameWithOwner": "example/action", "commit": map[string]any{"oid": pinnedSHA}, "tag": map[string]any{"oid": liveSHA}, "tagRef": map[string]any{}},
			"a1": map[string]any{"nameWithOwner": "example/action", "commit": map[string]any{"oid": liveSHA}, "tag": map[string]any{"oid": liveSHA}, "tagRef": map[string]any{}},
		},
	}))
	reg.Register(
		httpmock.GraphQLForRepo("example", "action"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("example/action", liveSHA, nodeActionYAML),
			},
		}),
	)
	// Compare API: rate limited.
	reg.RegisterReusable(
		httpmock.REST("GET", "repos/example/action/compare/"),
		httpmock.StatusResponse(429),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: example/action@v1
`,
		"example/action@v1=sha1-"+pinnedSHA,
	)

	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-fix", "--json=valid,findings", workflowPath,
	)
	require.ErrorIs(t, err, errSilent, "an unverified pin blocks")

	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	assert.False(t, payload.Valid)

	var retryable []format.Finding
	categories := map[string]bool{}
	for _, f := range payload.Findings {
		categories[f.Category] = true
		if f.Retryable {
			retryable = append(retryable, f)
		}
	}
	require.Len(t, retryable, 1, "%+v", payload.Findings)
	assert.Equal(t, "error", retryable[0].Severity)
	assert.Contains(t, retryable[0].Remediation, "or use a token with a higher rate limit")
	assert.False(t, categories["unreachable-pin"], "should NOT have unreachable-pin when rate limited: %+v", payload.Findings)
	assert.False(t, categories["ref-moved"], "should NOT downgrade to ref-moved when rate limited: %+v", payload.Findings)
	assert.False(t, categories["valid"], "rate-limited ancestry must not regress to CategoryValid: %+v", payload.Findings)
}

func TestCheckCommand_JSONDependenciesWithRequiredBy(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	registerParity(reg)
	// The pins moved; their history checks confirm the moves.
	reg.RegisterReusable(httpmock.REST("GET", `repos/actions/[^/]+/compare/`), compareAhead)

	compositeYAML := "name: Setup Go\nruns:\n  using: composite\n  steps:\n    - uses: actions/cache/save@v4\n"

	// Per-ref resolution queries (parallel resolver resolves one ref per worker).
	reg.Register(
		httpmock.GraphQLForRepo("actions", "checkout"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/checkout", "de0fac2e4500dabe0009e67214ff5f5447ce83dd", nodeActionYAML),
			},
		}),
	)
	reg.Register(
		httpmock.GraphQLForRepo("actions", "setup-go"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/setup-go", "d35c59abb061a4a6fb18e82ac0862c26744d6ab5", compositeYAML),
			},
		}),
	)
	// Transitive dep discovered from composite (cache/save).
	reg.Register(
		httpmock.GraphQLForRepo("actions", "cache"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/cache", "5a3ec84eff668545956fd18022155c47e93e2684", nodeActionYAML),
			},
		}),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
      - uses: actions/setup-go@v6
`,
		"actions/checkout@v6",
		"actions/setup-go@v6",
		// Transitive dependency (via actions/setup-go@v6).
		"actions/cache@v4",
	)

	// Test per-workflow dependencies view
	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-fix", "--json=workflows", workflowPath,
	)
	require.NoError(t, err)

	var payload struct {
		Workflows []struct {
			Path         string              `json:"path"`
			Valid        bool                `json:"valid"`
			Dependencies []format.Dependency `json:"dependencies"`
		} `json:"workflows"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	require.Len(t, payload.Workflows, 1)

	wf := payload.Workflows[0]
	assert.True(t, wf.Valid)
	require.Len(t, wf.Dependencies, 3)

	// Find the transitive dep
	var transitiveDep *format.Dependency
	for i := range wf.Dependencies {
		if wf.Dependencies[i].NWO == "actions/cache" {
			transitiveDep = &wf.Dependencies[i]
			break
		}
	}
	require.NotNil(t, transitiveDep, "transitive dep actions/cache should be present")
	assert.False(t, transitiveDep.Direct)
	assert.Equal(t, []string{"actions/setup-go@v6"}, transitiveDep.RequiredBy)

	// Direct deps should NOT have required_by
	for _, d := range wf.Dependencies {
		if d.Direct {
			assert.Empty(t, d.RequiredBy, "direct dep %s should not have required_by", d.NWO)
		}
	}
}

func TestCheckCommand_JSONDependenciesInfersRequiredByWithoutComments(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)
	registerParity(reg)
	// The pins moved; their history checks confirm the moves.
	reg.RegisterReusable(httpmock.REST("GET", `repos/actions/[^/]+/compare/`), compareAhead)

	compositeYAML := "name: Setup Go\nruns:\n  using: composite\n  steps:\n    - uses: actions/cache/save@v4\n"

	reg.Register(
		httpmock.GraphQLForRepo("actions", "setup-go"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/setup-go", "d35c59abb061a4a6fb18e82ac0862c26744d6ab5", compositeYAML),
			},
		}),
	)
	reg.Register(
		httpmock.GraphQLForRepo("actions", "cache"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/cache", "5a3ec84eff668545956fd18022155c47e93e2684", nodeActionYAML),
			},
		}),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/setup-go@v6
`,
		"actions/setup-go@v6",
		"actions/cache@v4",
	)

	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-fix", "--json=workflows", workflowPath,
	)
	require.NoError(t, err)

	var payload struct {
		Workflows []struct {
			Dependencies []format.Dependency `json:"dependencies"`
		} `json:"workflows"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	require.Len(t, payload.Workflows, 1)

	var transitiveDep *format.Dependency
	for i := range payload.Workflows[0].Dependencies {
		if payload.Workflows[0].Dependencies[i].NWO == "actions/cache" {
			transitiveDep = &payload.Workflows[0].Dependencies[i]
			break
		}
	}
	require.NotNil(t, transitiveDep, "transitive dep actions/cache should be present")
	assert.False(t, transitiveDep.Direct)
	assert.Equal(t, []string{"actions/setup-go@v6"}, transitiveDep.RequiredBy)
}

func TestCheckCommand_JSONDefaultFieldsExcludesDependencies(t *testing.T) {
	reg := &httpmock.Registry{}
	reg.RegisterReusable(httpmock.REST("GET", `repos/actions/[^/]+/compare/`), compareAhead)
	defer reg.Verify(t)

	reg.Register(
		httpmock.GraphQLForRepo("actions", "checkout"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/checkout", "de0fac2e4500dabe0009e67214ff5f5447ce83dd", nodeActionYAML),
			},
		}),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
`,
		"actions/checkout@v6",
	)

	// --json with no value should use the default fields (valid,findings,workflows)
	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-fix", "--json", workflowPath,
	)
	require.NoError(t, err)

	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(stdout), &raw))

	// Default should include valid, findings, workflows
	assert.Contains(t, raw, "valid")
	assert.Contains(t, raw, "findings")
	assert.Contains(t, raw, "workflows")
	// Default should NOT include dependencies (opt-in only)
	assert.NotContains(t, raw, "dependencies", "default --json should not include top-level dependencies to avoid duplication with workflows")
}

// TestCheck_SeedFromLockfile_SkipsHTTPForCachedDeps verifies that
// SeedFromLockfile pre-warms the resolution cache so known deps skip
// network calls, while new deps still resolve from the network.
// The workflow has two deps: checkout (in lockfile) and setup-go (not in
// lockfile). Only setup-go should hit the HTTP mock.
func TestCheck_SeedFromLockfile_SkipsHTTPForCachedDeps(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	checkoutSHA := "de0fac2e4500dabe0009e67214ff5f5447ce83dd"
	setupGoSHA := "4a3601121dd01d1626a1e23e37211e3254c1c06c"

	// Only register an HTTP stub for setup-go (the NEW dep).
	// No stub for checkout — the seed must serve it from cache.
	reg.Register(
		httpmock.GraphQLForRepo("actions", "setup-go"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/setup-go", setupGoSHA, nodeActionYAML),
			},
		}),
	)

	// Workflow references both, but lockfile only has checkout.
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	wfBody := strings.TrimSpace(`
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
      - uses: actions/setup-go@v6
`) + "\n"
	wfPath := filepath.Join(dir, ".github", "workflows", "workflow.yml")
	require.NoError(t, os.WriteFile(wfPath, []byte(wfBody), 0o600))

	// Lockfile records ONLY checkout — setup-go is "new".
	lockYAML := "version: '" + parserlock.Version + "'\ndependencies:\n" +
		"  'actions/checkout@v6" + "':\n" +
		"    ref: 'v6'\n    commit: 'sha1-" + checkoutSHA + "'\n    owner_id: 1\n    repo_id: 1\n" +
		"workflows:\n" +
		"  '.github/workflows/workflow.yml':\n" +
		"    - 'actions/checkout@v6" + "'\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".github", "workflows", "actions.lock"), []byte(lockYAML), 0o600))
	t.Chdir(dir)

	// Locked checkout is only parity-checked, never re-resolved.
	registerParity(reg)
	stdout, _, err := runCommandWithHTTP(t, reg,
		"--no-fix", "--json=valid,findings",
		".github/workflows/workflow.yml",
	)
	// setup-go is resolved but not yet pinned → "not-pinned" finding → errSilent.
	// That's expected: we're testing that checkout was served from cache, not
	// that the overall check passes.
	require.ErrorIs(t, err, errSilent)

	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))

	// The finding should be about setup-go being unpinned, NOT about checkout.
	// If checkout required an HTTP call, reg.Verify would fail (no stub registered).
	require.Len(t, payload.Findings, 1)
	assert.Equal(t, "not-pinned", payload.Findings[0].Category)
	assert.Contains(t, payload.Findings[0].Dependency, "setup-go")
}

// TestCheck_NoFix_WritesNothing proves --no-fix is read-only: it reports
// findings and returns a non-zero exit, but never touches the workflow or the
// lockfile on disk. setup-go is unpinned (a blocking finding under --no-fix),
// so the run exits errSilent while leaving both files byte-for-byte unchanged.
func TestCheck_NoFix_WritesNothing(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	checkoutSHA := "de0fac2e4500dabe0009e67214ff5f5447ce83dd"
	setupGoSHA := "4a3601121dd01d1626a1e23e37211e3254c1c06c"

	// setup-go is the unpinned (new) dep — it resolves from the mock. checkout
	// is seeded from the lockfile and must not hit the network.
	reg.Register(
		httpmock.GraphQLForRepo("actions", "setup-go"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/setup-go", setupGoSHA, nodeActionYAML),
			},
		}),
	)

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	wfBody := strings.TrimSpace(`
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
      - uses: actions/setup-go@v6
`) + "\n"
	wfPath := filepath.Join(dir, ".github", "workflows", "workflow.yml")
	require.NoError(t, os.WriteFile(wfPath, []byte(wfBody), 0o600))

	lockYAML := "version: '" + parserlock.Version + "'\ndependencies:\n" +
		"  'actions/checkout@v6" + "':\n" +
		"    ref: 'v6'\n    commit: 'sha1-" + checkoutSHA + "'\n    owner_id: 1\n    repo_id: 1\n" +
		"workflows:\n" +
		"  '.github/workflows/workflow.yml':\n" +
		"    - 'actions/checkout@v6" + "'\n"
	lockPath := filepath.Join(dir, ".github", "workflows", "actions.lock")
	require.NoError(t, os.WriteFile(lockPath, []byte(lockYAML), 0o600))
	t.Chdir(dir)

	wfBefore, err := os.ReadFile(wfPath)
	require.NoError(t, err)
	lockBefore, err := os.ReadFile(lockPath)
	require.NoError(t, err)

	// Terminal mode (no --json), read-only. setup-go is unpinned → !valid →
	// errSilent.
	_, _, runErr := runCommandWithHTTP(t, reg,
		"--no-fix", ".github/workflows/workflow.yml",
	)
	require.ErrorIs(t, runErr, errSilent)

	wfAfter, err := os.ReadFile(wfPath)
	require.NoError(t, err)
	lockAfter, err := os.ReadFile(lockPath)
	require.NoError(t, err)

	assert.Equal(t, string(wfBefore), string(wfAfter), "--no-fix must not modify the workflow")
	assert.Equal(t, string(lockBefore), string(lockAfter), "--no-fix must not modify the lockfile")
}

// TestCheck_DefaultJSON_AutofixWrites proves --json is a renderer, not a
// read-only switch: a bare --json run (no --no-fix) still autofixes. setup-go
// is unpinned but fixable, so the pipeline pins it, writes the lockfile, and
// exits 0 — while stdout carries the JSON render. The single dep uses a
// full-semver ref (v6.0.0), so neither tag narrowing nor reverse lookup needs
// the network; the remaining metadata stub covers the lockfile write.
func TestCheck_DefaultJSON_AutofixWrites(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	setupGoSHA := "4a3601121dd01d1626a1e23e37211e3254c1c06c"

	// Resolve setup-go@v6.0.0 → setupGoSHA.
	reg.Register(
		httpmock.GraphQLForRepo("actions", "setup-go"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/setup-go", setupGoSHA, nodeActionYAML),
			},
		}),
	)
	repoMeta := httpmock.JSONResponse(map[string]any{
		"id":    2,
		"owner": map[string]any{"id": 1},
	})
	reg.Register(httpmock.REST("GET", `repos/actions/setup-go$`), repoMeta)

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o755))
	wfBody := strings.TrimSpace(`
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/setup-go@v6.0.0
`) + "\n"
	wfPath := filepath.Join(dir, ".github", "workflows", "workflow.yml")
	require.NoError(t, os.WriteFile(wfPath, []byte(wfBody), 0o600))
	t.Chdir(dir)

	// Bare --json: renderer only, autofix still runs.
	stdout, _, err := runCommandWithHTTP(t, reg,
		"--json=valid,findings",
		".github/workflows/workflow.yml",
	)
	require.NoError(t, err)

	// stdout is the JSON render — proves --json still selects the renderer.
	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))

	// The lockfile gained the setup-go pin — proves --json no longer implies
	// read-only.
	pins := readTempLockfilePins(t)
	assert.Contains(t, pins, "actions/setup-go", "autofix should have pinned setup-go")
}

// TestCheck_Relock_DetectsRefMovementDespiteLockfile is a regression test
// ensuring --relock does NOT seed the resolution cache. If seeding occurred,
// the resolver would return the stale lockfile SHA and the ref-moved finding
// would be suppressed — exactly the bug we fixed.
func TestCheck_Relock_DetectsRefMovementDespiteLockfile(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	staleSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	liveSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	// HTTP returns the LIVE SHA (different from what the lockfile recorded).
	reg.Register(
		httpmock.GraphQLForRepo("example", "action"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("example/action", liveSHA, nodeActionYAML),
			},
		}),
	)

	// Compare API: staleSHA is a legitimate ancestor of liveSHA (tag moved forward).
	reg.Register(
		httpmock.REST("GET", "repos/example/action/compare/"),
		httpmock.JSONResponse(map[string]any{
			"status": "ahead",
			"merge_base_commit": map[string]any{
				"sha": staleSHA,
			},
		}),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: example/action@v1
`,
		"example/action@v1=sha1-"+staleSHA,
	)

	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-fix", "--json=valid,findings", workflowPath,
	)
	// ref-moved is a warning (valid=true), not an error.
	require.NoError(t, err, "ref-moved is a warning, should not error")

	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	assert.True(t, payload.Valid, "ref-moved is a warning")

	hasRefMoved := false
	for _, f := range payload.Findings {
		if f.Category == "ref-moved" {
			hasRefMoved = true
			assert.Equal(t, "run `gh actions-lock --relock` to refresh the lock entry", f.Remediation)
		}
	}
	assert.True(t, hasRefMoved,
		"--relock must detect ref movement (stale lockfile SHA vs live SHA); "+
			"if this fails, SeedFromLockfile is poisoning the resolution cache during relock: %+v",
		payload.Findings)
}

func TestCheckCommand_JSONDeduplicatesDependencies(t *testing.T) {
	// When two workflow files share the same dep, top-level dependencies
	// should deduplicate them.
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	// No HTTP stub: both workflows are fully recorded in the lockfile, so
	// the fast path skips every network round-trip. The dedup logic under
	// test operates purely on the inventory built from disk.

	wf1 := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
`,
		"actions/checkout@v6",
	)

	wf2Path := filepath.Join(filepath.Dir(wf1), "workflow2.yml")
	require.NoError(t, os.WriteFile(wf2Path, []byte(strings.TrimSpace(`
name: deploy
on: push
jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v6
`)+"\n"), 0o600))

	// Add wf2's deps to the lockfile (writeTempWorkflow only seeded wf1).
	writeTempLockfile(t, ".", "workflow.yml",
		[]string{"actions/checkout@v6"})
	// Replace with a multi-workflow lockfile.
	lockYAML := "version: " + parserlock.Version + "\n" +
		"dependencies:\n" +
		"  actions/checkout@v6:\n" +
		"    ref: v6\n    commit: sha1-de0fac2e4500dabe0009e67214ff5f5447ce83dd\n    owner_id: 1\n    repo_id: 1\n" +
		"workflows:\n" +
		"  .github/workflows/workflow.yml:\n" +
		"    - actions/checkout@v6\n" +
		"  .github/workflows/workflow2.yml:\n" +
		"    - actions/checkout@v6\n"
	require.NoError(t, os.WriteFile(filepath.Join(".github", "workflows", "actions.lock"), []byte(lockYAML), 0o600))

	stdout, _, err := runCommandWithHTTP(t, reg,
		"--no-fix", "--json=dependencies", wf1, wf2Path,
	)
	require.NoError(t, err)

	var payload struct {
		Dependencies []format.Dependency `json:"dependencies"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))

	// Should be deduplicated — 1 dep, not 2
	assert.Len(t, payload.Dependencies, 1, "top-level dependencies should be deduplicated across workflows")
	assert.Equal(t, "actions/checkout", payload.Dependencies[0].NWO)
}

func TestRootCommand_JSONExpandsDirectoryArguments(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	dir := t.TempDir()
	first := filepath.Join(dir, "first.yml")
	second := filepath.Join(dir, "second.yaml")
	ignored := filepath.Join(dir, "notes.txt")
	workflow := []byte(strings.TrimSpace(`
name: run only
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo ok
`) + "\n")
	require.NoError(t, os.WriteFile(first, workflow, 0o600))
	require.NoError(t, os.WriteFile(second, workflow, 0o600))
	require.NoError(t, os.WriteFile(ignored, []byte("not a workflow\n"), 0o600))

	// No lockfile, so both workflows are untracked and the run fails.
	stdout, _, err := runCommandWithHTTP(t, reg, "--no-fix", "--json=valid,workflows", dir)
	require.ErrorIs(t, err, errSilent)

	var payload struct {
		Workflows []struct {
			Path string `json:"path"`
		} `json:"workflows"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	require.Len(t, payload.Workflows, 2)
	assert.Equal(t, first, payload.Workflows[0].Path)
	assert.Equal(t, second, payload.Workflows[1].Path)
}

func TestCheckCommand_JSONLoadErrorIsInvalid(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	missingPath := filepath.Join(t.TempDir(), "missing.yml")
	stdout, _, err := runCommandWithHTTP(t, reg, "--no-fix", "--json=valid,findings", missingPath)
	require.ErrorIs(t, err, errSilent)

	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload))
	assert.False(t, payload.Valid)
	require.Len(t, payload.Findings, 1)
	assert.Equal(t, "error", payload.Findings[0].Severity)
}

func TestCheckCommand_LoadErrorFailsFixMode(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	workflowPath := writeTempWorkflow(t, "name: [")
	_, stderr, err := runCommandWithHTTP(t, reg, workflowPath)
	require.ErrorIs(t, err, errSilent)
	assert.NotContains(t, stderr, "All 1 workflow valid")
}

// TestCheck_Relock_BumpsMovedBranchRef covers github/actions-dispatch#751:
// a branch ref (main) whose upstream head advanced is trusted as-is on a
// normal run. --relock must
// re-resolve it and rewrite the lockfile to the new live SHA.
func TestCheck_Relock_BumpsMovedBranchRef(t *testing.T) {
	reg := &httpmock.Registry{}

	staleSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	liveSHA := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	reg.Register(
		httpmock.GraphQLForRepo("example", "action"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("example/action", liveSHA, nodeActionYAML),
			},
		}),
	)
	// staleSHA is a legitimate ancestor of liveSHA (branch advanced) → ref-moved.
	reg.Register(
		httpmock.REST("GET", "repos/example/action/compare/"),
		httpmock.JSONResponse(map[string]any{
			"status": "ahead",
			"merge_base_commit": map[string]any{
				"sha": staleSHA,
			},
		}),
	)
	// Reverse-lookup stubs: main resolves to the live head; no tags.
	reg.Register(
		httpmock.REST("GET", "repos/example/action/branches"),
		httpmock.JSONResponse([]any{
			map[string]any{"name": "main", "commit": map[string]any{"sha": liveSHA}},
		}),
	)
	reg.Register(
		httpmock.REST("GET", "repos/example/action/tags"),
		httpmock.JSONResponse([]any{}),
	)

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: example/action@main
`,
		"example/action@main=sha1-"+staleSHA,
	)

	stdout, _, err := runCommandWithHTTP(t, reg,
		"--relock", "--no-narrow", workflowPath,
	)
	require.NoError(t, err, "stdout:\n%s", stdout)

	pins := readTempLockfilePins(t)
	assert.Contains(t, pins, liveSHA, "--relock should rewrite the lockfile to the live SHA")
	assert.NotContains(t, pins, staleSHA, "--relock should drop the stale SHA")
}

// TestCheck_DefaultRun_DoesNotBumpBranchRef is the counterpart to the relock
// test: without --relock a mutable branch ref is trusted from the lockfile
// (fast path, no network) and its recorded SHA is left as-is.
func TestCheck_DefaultRun_DoesNotBumpBranchRef(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t) // no stubs should be hit on the fast path

	staleSHA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: example/action@main
`,
		"example/action@main=sha1-"+staleSHA,
	)

	_, _, err := runCommandWithHTTP(t, reg, workflowPath)
	require.NoError(t, err)

	assert.Contains(t, readTempLockfilePins(t), staleSHA,
		"a default run must not bump a trusted branch ref")
}

// TestCheck_MixedCaseUsesAcrossWorkflowsPinsEach pins the same action written
// with two casings in two workflows. The resolver cache folds owner/repo case,
// so both workflows get back the first spelling; every workflow must still
// record the pin as a direct dependency instead of an empty list.
func TestCheck_MixedCaseUsesAcrossWorkflowsPinsEach(t *testing.T) {
	reg := &httpmock.Registry{}
	defer reg.Verify(t)

	checkoutSHA := "11bd71901bbe5b1630ceea73d27597364c9af683"
	reg.Register(
		httpmock.GraphQLForRepo("actions", "checkout"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("actions/checkout", checkoutSHA, nodeActionYAML),
			},
		}),
	)
	reg.Register(httpmock.REST("GET", `repos/actions/checkout$`), httpmock.JSONResponse(map[string]any{
		"id":    2,
		"owner": map[string]any{"id": 1},
	}))

	dir := t.TempDir()
	wfDir := filepath.Join(dir, ".github", "workflows")
	require.NoError(t, os.MkdirAll(wfDir, 0o755))
	write := func(name, uses string) {
		body := "on: push\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: " + uses + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(wfDir, name), []byte(body), 0o600))
	}
	write("a.yml", "actions/checkout@v4.2.2")
	write("b.yml", "Actions/Checkout@v4.2.2")
	t.Chdir(dir)

	_, _, err := runCommandWithHTTP(t, reg)
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(wfDir, "actions.lock"))
	require.NoError(t, err)
	file, err := parserlock.Parse(data)
	require.NoError(t, err)
	want := []string{"actions/checkout@v4.2.2"}
	assert.Equal(t, want, file.Workflows[".github/workflows/a.yml"])
	assert.Equal(t, want, file.Workflows[".github/workflows/b.yml"])
}

// TestCheck_BareSHAOffHistoryRefuses: a bare SHA no upstream tag or branch
// contains (a fork commit served under the upstream name) is refused with
// its own finding, the same in the terminal and in --json, and nothing is
// written.
func TestCheck_BareSHAOffHistoryRefuses(t *testing.T) {
	const (
		impostor = "11d0dfc58a242e392d9695aa26812e1d1eb8e439"
		head     = "11bd71901bbe5b1630ceea73d27597364c9af683"
	)
	stubs := func() *httpmock.Registry {
		reg := &httpmock.Registry{}
		reg.Register(
			httpmock.GraphQLForRepo("actions", "checkout"),
			httpmock.JSONResponse(map[string]any{
				"data": map[string]any{"a0": testRepoResponse("actions/checkout", impostor, nodeActionYAML)},
			}),
		)
		reg.Register(
			httpmock.REST("GET", `repos/actions/checkout$`),
			httpmock.JSONResponse(map[string]any{"default_branch": "main", "id": 2, "owner": map[string]any{"id": 1}}),
		)
		reg.Register(
			httpmock.REST("GET", `repos/actions/checkout/git/ref/heads/main`),
			httpmock.JSONResponse(map[string]any{"ref": "refs/heads/main", "object": map[string]any{"sha": head, "type": "commit"}}),
		)
		reg.Register(httpmock.REST("GET", `repos/actions/checkout/tags`), httpmock.JSONResponse(httpmock.TagListResponse("v4.2.2", head)))
		reg.Register(httpmock.REST("GET", `repos/actions/checkout/releases`), httpmock.JSONResponse([]map[string]any{}))
		for range 4 {
			reg.Register(httpmock.REST("GET", `repos/actions/checkout/branches`), httpmock.JSONResponse(httpmock.BranchListResponse("main", head)))
			reg.Register(
				httpmock.REST("GET", `repos/actions/checkout/compare/`),
				httpmock.JSONResponse(map[string]any{"status": "diverged", "merge_base_commit": map[string]any{"sha": head}}),
			)
		}
		return reg
	}
	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@`+impostor+`
`)

	_, stderr, err := runCommandWithHTTP(t, stubs(), workflowPath)
	require.ErrorIs(t, err, errSilent)
	assert.Contains(t, stderr, "Pinned commit not in upstream history actions/checkout@"+impostor)
	assert.Contains(t, stderr, "fork or impostor commit")
	assert.NotContains(t, stderr, "could not be resolved")
	assert.NotContains(t, stderr, "Not pinned")
	assert.NoFileExists(t, filepath.Join(filepath.Dir(workflowPath), "actions.lock"))

	stdout, _, err := runCommandWithHTTP(t, stubs(), "--json=valid,findings", workflowPath)
	require.Error(t, err)
	var payload struct {
		Valid    bool             `json:"valid"`
		Findings []format.Finding `json:"findings"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &payload), stdout)
	assert.False(t, payload.Valid)
	var cats []string
	for _, f := range payload.Findings {
		cats = append(cats, f.Category)
	}
	assert.Contains(t, cats, "unreachable-pin")
	assert.NotContains(t, cats, "not-pinned")

	_, _, err = runCommandWithHTTP(t, &httpmock.Registry{}, "--verify-local", workflowPath)
	require.ErrorIs(t, err, errSilent, "an unlocked bare SHA must not pass the offline gate")
}

// TestFreshMalformedRemoteRefCannotOnboard: a remote-looking uses: value the
// parser rejects is never skipped, in a workflow or a $/ composite, in
// any mode or transport. Nothing is fetched or written.
func TestFreshMalformedRemoteRefCannotOnboard(t *testing.T) {
	for _, rejected := range []string{"actions/checkout@main:action.yml", "actions/checkout/.github/workflows/ci.yml@v4", "actions/checkout@rel@1"} {
		t.Run(rejected, func(t *testing.T) { testMalformedRemoteRefCannotOnboard(t, rejected) })
	}
}

func testMalformedRemoteRefCannotOnboard(t *testing.T, rejected string) {
	for _, surface := range []string{"workflow", "self composite"} {
		for _, proxy := range []bool{false, true} {
			for _, refresh := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/proxy=%t/refresh=%t", surface, proxy, refresh), func(t *testing.T) {
					if proxy {
						t.Setenv("GH_ACTIONS_LOCK_DEPENDABOT_PROXY", "1")
					}
					dir := t.TempDir()
					require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
					workflowPath := filepath.Join(dir, ".github", "workflows", "ci.yml")
					require.NoError(t, os.MkdirAll(filepath.Dir(workflowPath), 0o755))
					use := rejected
					var actionPath string
					var action []byte
					if surface == "self composite" {
						use = "$/outer"
						actionPath = filepath.Join(dir, "outer", "action.yml")
						action = []byte("runs:\n  using: composite\n  steps:\n    - uses: " + rejected + "\n")
						require.NoError(t, os.MkdirAll(filepath.Dir(actionPath), 0o755))
						require.NoError(t, os.WriteFile(actionPath, action, 0o600))
					}
					workflow := []byte("on: push\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: " + use + "\n")
					require.NoError(t, os.WriteFile(workflowPath, workflow, 0o600))
					t.Chdir(dir)
					transport := &requestCountingTransport{}
					args := []string{"--no-interactive", "--no-narrow", workflowPath}
					if refresh {
						args = append(args, "--relock", "--accept-moved")
					}

					_, stderr, err := runCommandWithHTTP(t, transport, args...)

					assert.Error(t, err, stderr)
					assert.Contains(t, stderr, rejected)
					assert.Zero(t, transport.calls.Load())
					assert.NoFileExists(t, filepath.Join(filepath.Dir(workflowPath), "actions.lock"))
					got, readErr := os.ReadFile(workflowPath)
					require.NoError(t, readErr)
					assert.Equal(t, workflow, got)
					if actionPath != "" {
						got, readErr := os.ReadFile(actionPath)
						require.NoError(t, readErr)
						assert.Equal(t, action, got)
					}
				})
			}
		}
	}
}

// TestRemoteCompositeMalformedRefBlocks: a fetched composite whose uses:
// can't be parsed blocks the run instead of locking without that child.
func TestRemoteCompositeMalformedRefBlocks(t *testing.T) {
	tests := map[string]string{
		"actions/checkout@main:action.yml":             "uses: actions/checkout@main:action.yml is not an action reference the Actions backend accepts",
		"actions/checkout/.github/workflows/ci.yml@v4": "reusable workflows should be referenced at the top-level `jobs.<job_id>.uses` key, not within steps",
		"actions/checkout@rel@1":                       "uses: actions/checkout@rel@1 has more than one @",
	}
	for use, want := range tests {
		t.Run(use, func(t *testing.T) { testRemoteCompositeMalformedRef(t, use, want) })
	}
}

func testRemoteCompositeMalformedRef(t *testing.T, use, want string) {
	const sha = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	composite := "name: c\nruns:\n  using: composite\n  steps:\n    - uses: " + use + "\n"
	reg := &httpmock.Registry{}
	reg.Register(httpmock.GraphQLForRepo("octo", "composite"), httpmock.JSONResponse(map[string]any{
		"data": map[string]any{"a0": testRepoResponse("octo/composite", sha, composite)},
	}))
	path := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: octo/composite@v1
`)

	_, stderr, err := runCommandWithHTTP(t, reg, "--no-narrow", "--no-interactive", path)
	require.ErrorIs(t, err, errSilent, stderr)
	assert.Contains(t, stderr, want)
	assert.NoFileExists(t, filepath.Join(filepath.Dir(path), "actions.lock"))
}

// TestUppercaseSHAUseMatchesLowercaseKey: the lockfile spells full SHAs in
// lowercase and a workflow may not; the workflow is left as written.
func TestUppercaseSHAUseMatchesLowercaseKey(t *testing.T) {
	lower := "94de994a9f6fffee200243214e17002e2920bb59"
	upper := strings.ToUpper(lower)
	path := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: octo/action@`+upper+`
`, "octo/action@"+upper+"=sha1-"+upper+"=v1")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	_, stderr, err := runCommandWithHTTP(t, &httpmock.Registry{}, "--verify-local", path)
	require.NoError(t, err, stderr)

	reg := &httpmock.Registry{}
	reg.Register(httpmock.GraphQLForRepo("octo", "action"), httpmock.JSONResponse(map[string]any{
		"data": map[string]any{"a0": testRepoResponse("octo/action", lower, nodeActionYAML)},
	}))
	_, stderr, err = runCommandWithHTTP(t, reg, "--no-narrow", "--no-interactive", path)
	require.NoError(t, err, stderr)

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
	lock := readTempLockfilePins(t)
	assert.Contains(t, lock, "'octo/action@"+lower+"':")
	assert.NotContains(t, lock, upper)

	_, stderr, err = runCommandWithHTTP(t, &httpmock.Registry{}, "--verify-local", path)
	require.NoError(t, err, stderr)
}

// TestRemoteCompositeUppercaseSHAChildLocksLowercase: a composite's child
// pinned by an uppercase full SHA is locked under the lowercase key.
func TestRemoteCompositeUppercaseSHAChildLocksLowercase(t *testing.T) {
	const sha = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	child := "94de994a9f6fffee200243214e17002e2920bb59"
	composite := "name: c\nruns:\n  using: composite\n  steps:\n    - uses: actions/checkout@" + strings.ToUpper(child) + "\n"
	reg := &httpmock.Registry{}
	reg.Register(httpmock.GraphQLForRepo("octo", "composite"), httpmock.JSONResponse(map[string]any{
		"data": map[string]any{"a0": testRepoResponse("octo/composite", sha, composite)},
	}))
	reg.Register(httpmock.GraphQLForRepo("actions", "checkout"), httpmock.JSONResponse(map[string]any{
		"data": map[string]any{"a0": testRepoResponse("actions/checkout", child, nodeActionYAML)},
	}))
	reg.Register(httpmock.REST("GET", `repos/actions/checkout/tags`), httpmock.JSONResponse(httpmock.TagListResponse("v4.2.0", child)))
	reg.Register(httpmock.REST("GET", `repos/actions/checkout/git/ref/heads/main`),
		httpmock.JSONResponse(map[string]any{"ref": "refs/heads/main", "object": map[string]any{"sha": child, "type": "commit"}}))
	reg.Register(httpmock.REST("GET", `repos/actions/checkout/branches`), httpmock.JSONResponse(httpmock.BranchListResponse("main", child)))
	reg.Register(httpmock.REST("GET", `repos/actions/checkout$`),
		httpmock.JSONResponse(map[string]any{"full_name": "actions/checkout", "default_branch": "main", "id": 1, "owner": map[string]any{"id": 1}}))
	reg.Register(httpmock.REST("GET", `repos/octo/composite$`),
		httpmock.JSONResponse(map[string]any{"full_name": "octo/composite", "default_branch": "main", "id": 2, "owner": map[string]any{"id": 2}}))
	httpmock.NoTagsNamed(reg, "actions", "checkout")
	reg.Register(httpmock.REST("GET", `^/repos/actions/checkout/git/ref/heads/v4\.2\.0$`), httpmock.StatusResponse(http.StatusNotFound))
	isolateRunLogs(t)
	path := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: octo/composite@v1
`)

	_, stderr, err := runCommandWithHTTP(t, parityFallback{reg}, "--no-narrow", "--no-interactive", path)
	require.NoError(t, err, stderr)
	lock := readTempLockfilePins(t)
	assert.Contains(t, lock, "- 'actions/checkout@"+child+"'")
	assert.Contains(t, lock, "'actions/checkout@"+child+"':")
	assert.NotContains(t, lock, strings.ToUpper(child))

	_, stderr, err = runCommandWithHTTP(t, &httpmock.Registry{}, "--verify-local", path)
	require.NoError(t, err, stderr)
}

// TestSHAUseSharedWithRemoteCompositeConverges: the workflow and a remote
// composite both use actions/checkout at the same full SHA (#310). The first
// run rewrites the workflow's use to the tag and keeps the SHA key for the
// composite's edge, so a second run changes nothing.
func TestSHAUseSharedWithRemoteCompositeConverges(t *testing.T) {
	const sha = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	child := "94de994a9f6fffee200243214e17002e2920bb59"
	composite := "name: c\nruns:\n  using: composite\n  steps:\n    - uses: actions/checkout@" + child + "\n"
	reg := &httpmock.Registry{}
	stubGraph(t, reg, nil,
		map[string]string{"octo/composite": sha, "actions/checkout": child},
		map[string]string{"octo/composite": composite})
	reg.RegisterReusable(httpmock.REST("GET", `repos/actions/checkout/tags`), httpmock.JSONResponse(httpmock.TagListResponse("v4.2.0", child)))
	reg.RegisterReusable(httpmock.REST("GET", `repos/actions/checkout/git/ref/tags/v4\.2\.0$`),
		httpmock.JSONResponse(httpmock.GitRefResponse("refs/tags/v4.2.0", child)))
	reg.RegisterReusable(httpmock.REST("GET", `repos/actions/checkout/git/ref/heads/v4\.2\.0$`), httpmock.StatusResponse(http.StatusNotFound))
	reg.RegisterReusable(httpmock.REST("GET", `repos/actions/checkout/git/ref/heads/main`),
		httpmock.JSONResponse(map[string]any{"ref": "refs/heads/main", "object": map[string]any{"sha": child, "type": "commit"}}))
	reg.RegisterReusable(httpmock.REST("GET", `repos/actions/checkout/branches`), httpmock.JSONResponse(httpmock.BranchListResponse("main", child)))
	reg.RegisterReusable(httpmock.REST("GET", `repos/actions/checkout$`),
		httpmock.JSONResponse(map[string]any{"full_name": "actions/checkout", "default_branch": "main", "id": 1, "owner": map[string]any{"id": 1}}))
	reg.RegisterReusable(httpmock.REST("GET", `repos/octo/composite$`),
		httpmock.JSONResponse(map[string]any{"full_name": "octo/composite", "default_branch": "main", "id": 1, "owner": map[string]any{"id": 1}}))
	httpmock.NoTagsNamed(reg, "actions", "checkout")
	isolateRunLogs(t)
	path := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: octo/composite@v1.0.0
      - uses: actions/checkout@`+child+`
`)
	lockPath := filepath.Join(".github", "workflows", "actions.lock")

	_, stderr, err := runCommandWithHTTP(t, parityFallback{reg}, "--no-interactive", path)
	require.NoError(t, err, stderr)
	wf, err := os.ReadFile(path)
	require.NoError(t, err)
	lock, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	assert.Contains(t, string(wf), "uses: actions/checkout@v4.2.0\n")
	assert.Contains(t, string(lock), "'.github/workflows/workflow.yml':\n        - 'actions/checkout@v4.2.0'\n        - 'octo/composite@v1.0.0'\n")
	assert.Contains(t, string(lock), "uses:\n            - 'actions/checkout@"+child+"'\n")
	assert.Contains(t, string(lock), "'actions/checkout@"+child+"':")

	_, stderr, err = runCommandWithHTTP(t, parityFallback{reg}, "--no-interactive", path)
	require.NoError(t, err, stderr)
	wfAgain, err := os.ReadFile(path)
	require.NoError(t, err)
	lockAgain, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	assert.Equal(t, string(wf), string(wfAgain), "second run leaves the workflow alone")
	assert.Equal(t, string(lock), string(lockAgain), "second run leaves the lockfile alone")

	_, stderr, err = runCommandWithHTTP(t, &httpmock.Registry{}, "--verify-local", path)
	require.NoError(t, err, stderr)
}

// TestVerifyLocalAcceptsRecordedTagWithAt: a composite pins its child by full
// SHA, and the child's entry records the tag found for it, which contains @
// (as actions/attest-build-provenance's predicate@2.0.0 does).
func TestVerifyLocalAcceptsRecordedTagWithAt(t *testing.T) {
	child := "864457a58d4733d7f1574bd8821fa24e02cf7538"
	path := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/attest-build-provenance@v3.0.0
`)
	lock := "version: '" + parserlock.Version + "'\ndependencies:\n" +
		"  'actions/attest-build-provenance@v3.0.0':\n    ref: 'v3.0.0'\n    commit: 'sha1-" + strings.Repeat("e", 40) + "'\n    owner_id: 1\n    repo_id: 1\n" +
		"    uses:\n      - 'actions/attest-build-provenance@" + child + "'\n" +
		"  'actions/attest-build-provenance@" + child + "':\n    ref: 'predicate@2.0.0'\n    commit: 'sha1-" + child + "'\n    owner_id: 1\n    repo_id: 1\n" +
		"workflows:\n  '.github/workflows/workflow.yml':\n    - 'actions/attest-build-provenance@v3.0.0'\n"
	require.NoError(t, os.WriteFile(filepath.Join(".github", "workflows", "actions.lock"), []byte(lock), 0o600))

	_, stderr, err := runCommandWithHTTP(t, &httpmock.Registry{}, "--verify-local", path)
	require.NoError(t, err, stderr)
}

func TestCheck_ReusableWorkflowCallKeepsSHAFromSameRepositoryStep(t *testing.T) {
	const sha = "b6e2e70617bc3265edd6dab6c906732b2f1ae151"

	reg := &httpmock.Registry{}
	httpmock.NoTagsNamed(reg, "dawidd6", "action-download-artifact")
	reg.Register(httpmock.REST("GET", `^/repos/dawidd6/action-download-artifact/git/ref/heads/v21$`), httpmock.StatusResponse(http.StatusNotFound))
	reg.Register(
		httpmock.GraphQLForRepo("dawidd6", "action-download-artifact"),
		httpmock.JSONResponse(map[string]any{
			"data": map[string]any{
				"a0": testRepoResponse("dawidd6/action-download-artifact", sha, nodeActionYAML),
			},
		}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-download-artifact$`),
		httpmock.JSONResponse(map[string]any{
			"default_branch": "main",
			"id":             2,
			"owner":          map[string]any{"id": 1},
		}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-download-artifact/git/ref/heads/main`),
		httpmock.JSONResponse(map[string]any{
			"ref": "refs/heads/main", "object": map[string]any{"sha": sha, "type": "commit"},
		}),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-download-artifact/tags`),
		httpmock.JSONResponse(httpmock.TagListResponse("v21", sha)),
	)
	reg.Register(
		httpmock.REST("GET", `repos/dawidd6/action-download-artifact/releases`),
		httpmock.JSONResponse([]map[string]any{}),
	)

	call := "uses: dawidd6/action-download-artifact/.github/workflows/build.yml@" + sha + " # v21"
	workflowPath := writeTempWorkflow(t, `
name: ci
on: push
jobs:
  call:
    `+call+`
  test:
    needs: [call]
    runs-on: ubuntu-latest
    steps:
      - uses: dawidd6/action-download-artifact@`+sha+` # v21
`)

	_, _, err := runCommandWithHTTP(t, reg, workflowPath)
	require.NoError(t, err)

	workflow, err := os.ReadFile(workflowPath)
	require.NoError(t, err)
	assert.Contains(t, string(workflow), "      - uses: dawidd6/action-download-artifact@v21\n")
	assert.Contains(t, string(workflow), "    "+call+"\n")
}
