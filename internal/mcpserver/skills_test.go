package mcpserver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// connectSkills connects a skills-aware client to phial's server at the
// given protocol version.
func connectSkills(t *testing.T, version string) *mcp.ClientSession {
	t.Helper()
	_, v := connect(t)
	ctx := context.Background()
	ct, stt := mcp.NewInMemoryTransports()
	if _, err := New(v, testOptions).Connect(ctx, stt, nil); err != nil {
		t.Fatal(err)
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "skills-test"}, nil)
	if err := skills.AddMethods(c); err != nil {
		t.Fatal(err)
	}
	cs, err := c.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	if got := cs.InitializeResult().ProtocolVersion; got != version {
		t.Fatalf("negotiated %s, want %s", got, version)
	}
	return cs
}

var wantSkills = []string{"maintain", "route", "triage"}

// TestSkillsEmbedded checks the embedded files themselves: every skill has a
// SKILL.md with valid frontmatter whose name is its directory, and the set
// fits the limits Claude Code applies to MCP skills.
func TestSkillsEmbedded(t *testing.T) {
	dirs, err := fs.ReadDir(skillFiles, "skills")
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) == 0 || len(dirs) > 100 {
		t.Fatalf("%d skills; want 1 to 100", len(dirs))
	}
	for _, d := range dirs {
		if !d.IsDir() {
			t.Errorf("skills/%s is not a skill directory", d.Name())
			continue
		}
		root := path.Join("skills", d.Name())
		md, err := fs.ReadFile(skillFiles, path.Join(root, "SKILL.md"))
		if err != nil {
			t.Errorf("%s: %v", root, err)
			continue
		}
		if !strings.HasPrefix(string(md), "---\n") {
			t.Errorf("%s/SKILL.md does not start with YAML frontmatter", root)
		}
		fm, err := frontmatter(md)
		if err != nil {
			t.Errorf("%s: %v", root, err)
			continue
		}
		if fm.Name() != d.Name() {
			t.Errorf("%s: name %q does not match the directory", root, fm.Name())
		}
		if desc := fm.Description(); !strings.Contains(desc, ". Use ") {
			t.Errorf("%s: description must say when to use the skill: %q", root, desc)
		}
		total := 0
		_ = fs.WalkDir(skillFiles, root, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			b, _ := fs.ReadFile(skillFiles, p)
			total += len(b)
			if len(b) > 100<<10 {
				t.Errorf("%s is %d bytes; the limit is 100 KB", p, len(b))
			}
			if strings.ContainsAny(string(b), "—–") {
				t.Errorf("%s has an em or en dash", p)
			}
			return nil
		})
		if total > 400<<10 {
			t.Errorf("%s is %d bytes; the limit is 400 KB", root, total)
		}
	}
	var names []string
	for _, e := range catalog.entries {
		names = append(names, e.Frontmatter.Name())
	}
	if fmt.Sprint(names) != fmt.Sprint(wantSkills) {
		t.Fatalf("catalog = %v, want %v", names, wantSkills)
	}
}

func TestLoadSkillsRejectsBadSkills(t *testing.T) {
	for name, fsys := range map[string]fstest.MapFS{
		"name mismatch":   {"skills/a/SKILL.md": {Data: []byte("---\nname: b\ndescription: x\n---\nbody\n")}},
		"no frontmatter":  {"skills/a/SKILL.md": {Data: []byte("# a\n")}},
		"no description":  {"skills/a/SKILL.md": {Data: []byte("---\nname: a\n---\nbody\n")}},
		"missing SKILL":   {"skills/a/README.md": {Data: []byte("x")}},
		"not flat scalar": {"skills/a/SKILL.md": {Data: []byte("---\nname: a\ndescription: \"x\"\n---\nbody\n")}},
	} {
		if _, err := loadSkills(fsys); err == nil {
			t.Errorf("%s: loadSkills accepted it", name)
		}
	}
}

func TestSkillsOverMCP(t *testing.T) {
	cs := connectSkills(t, "2026-07-28")
	ctx := context.Background()

	caps := cs.InitializeResult().Capabilities
	if caps.Resources == nil || caps.Extensions[skills.ExtensionID] == nil || caps.Tools == nil || caps.Logging == nil {
		t.Fatalf("capabilities = %+v", caps)
	}

	page, err := skills.ListPage(ctx, cs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if page.TTLMs != 3_600_000 || page.CacheScope != "public" || page.NextCursor != "" {
		t.Fatalf("list cache = %d %q, cursor %q", page.TTLMs, page.CacheScope, page.NextCursor)
	}
	var names []string
	for _, s := range page.Skills {
		names = append(names, s.Frontmatter.Name())
	}
	if fmt.Sprint(names) != fmt.Sprint(wantSkills) {
		t.Fatalf("skills/list = %v, want %v", names, wantSkills)
	}

	read := 0
	for _, listed := range page.Skills {
		got, err := skills.Get(ctx, cs, &skills.GetSkillParams{URI: listed.URI})
		if err != nil {
			t.Fatalf("skills/get %s: %v", listed.URI, err)
		}
		if got.TTLMs != 3_600_000 || got.CacheScope != "public" {
			t.Fatalf("get cache = %d %q", got.TTLMs, got.CacheScope)
		}
		manifest, ok := got.Skill.Resources.List()
		if !ok || len(manifest) == 0 {
			t.Fatalf("%s has no static manifest", listed.URI)
		}
		for _, r := range manifest {
			res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: r.URI})
			if err != nil {
				t.Fatalf("resources/read %s: %v", r.URI, err)
			}
			if len(res.Contents) != 1 || res.Contents[0].URI != r.URI || res.Contents[0].Blob != nil {
				t.Fatalf("resources/read %s = %+v", r.URI, res.Contents)
			}
			body := []byte(res.Contents[0].Text)
			if int64(len(body)) != r.Size || fmt.Sprintf("sha256:%x", sha256.Sum256(body)) != r.Digest {
				t.Fatalf("%s: served %d bytes that do not match the manifest", r.URI, len(body))
			}
			if err := skills.VerifyResource(got.Skill, r.URI, body); err != nil {
				t.Fatal(err)
			}
			if r.URI == got.Skill.URI {
				if err := skills.VerifySkillMD(got.Skill, body); err != nil {
					t.Fatal(err)
				}
				if res.Contents[0].MIMEType != "text/markdown" {
					t.Errorf("%s MIME type %q", r.URI, res.Contents[0].MIMEType)
				}
			}
			read++
		}
	}
	if read != len(catalog.files) {
		t.Fatalf("read %d files, catalog has %d", read, len(catalog.files))
	}

	for _, uri := range []string{"skill://nope/SKILL.md", "skill://triage/OTHER.md"} {
		_, err = skills.Get(ctx, cs, &skills.GetSkillParams{URI: uri})
		wantInvalidParams(t, "skills/get "+uri, err)
	}
	_, err = cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: "skill://triage/missing.md"})
	wantInvalidParams(t, "resources/read of an unknown file", err)
}

func wantInvalidParams(t *testing.T, what string, err error) {
	t.Helper()
	var rpc *jsonrpc.Error
	if !errors.As(err, &rpc) || rpc.Code != jsonrpc.CodeInvalidParams {
		t.Errorf("%s: err = %v, want code %d", what, err, jsonrpc.CodeInvalidParams)
	}
}

// TestSkillsOverOlderProtocol records what a 2025-11-25 client sees: the
// extension and its methods still answer, without the cache hints that
// revision does not define. Claude Code itself only loads MCP skills over
// 2026-07-28.
func TestSkillsOverOlderProtocol(t *testing.T) {
	cs := connectSkills(t, "2025-11-25")
	ctx := context.Background()
	page, err := skills.ListPage(ctx, cs, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Skills) != len(wantSkills) {
		t.Fatalf("skills/list = %d skills", len(page.Skills))
	}
	got, err := skills.Get(ctx, cs, &skills.GetSkillParams{URI: "skill://route/SKILL.md"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: got.Skill.URI})
	if err != nil {
		t.Fatal(err)
	}
	if err := skills.VerifySkillMD(got.Skill, []byte(res.Contents[0].Text)); err != nil {
		t.Fatal(err)
	}
}
