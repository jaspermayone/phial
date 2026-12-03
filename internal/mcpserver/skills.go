package mcpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// skillFiles holds the Agent Skills that phial serves over the MCP Skills
// extension (io.modelcontextprotocol/skills). Each directory under skills/ is
// one skill, named by its directory, with a SKILL.md at its root.
//
// Skill content becomes model instructions, so it is static: it never
// includes phial text, subject descriptions or any other store data, which
// other people can write in shared pools. That is also why the content is the
// same for every identity and is cached with scope "public".
//
//go:embed skills
var skillFiles embed.FS

// skillTTL is how long a client may cache a skill entry or file. The content
// changes only with a new build, and the digests catch a stale copy.
const skillTTL = time.Hour

// skillFile is one file of one skill, as it is served.
type skillFile struct {
	uri, name, description, mime string
	body                         []byte
}

// skillCatalog is the parsed, verified set of embedded skills.
type skillCatalog struct {
	entries []*skills.Skill
	files   []skillFile
}

// catalog is built once: the embedded files cannot change at run time, and
// TestSkillsEmbedded keeps a broken skill out of a build.
var catalog = mustLoadSkills(skillFiles)

func mustLoadSkills(fsys fs.FS) *skillCatalog {
	c, err := loadSkills(fsys)
	if err != nil {
		panic(err)
	}
	return c
}

// loadSkills reads every skill under skills/ in fsys and builds its entry:
// the frontmatter of its SKILL.md and a manifest of every file with the
// digest and size of the bytes that resources/read serves.
func loadSkills(fsys fs.FS) (*skillCatalog, error) {
	dirs, err := fs.ReadDir(fsys, "skills")
	if err != nil {
		return nil, err
	}
	c := &skillCatalog{}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		name := d.Name()
		root := path.Join("skills", name)
		md, err := fs.ReadFile(fsys, path.Join(root, "SKILL.md"))
		if err != nil {
			return nil, fmt.Errorf("skill %s: %w", name, err)
		}
		fm, err := frontmatter(md)
		if err != nil {
			return nil, fmt.Errorf("skill %s: %w", name, err)
		}
		if fm.Name() != name {
			return nil, fmt.Errorf("skill %s: frontmatter name %q must equal the directory name", name, fm.Name())
		}
		if fm.Description() == "" {
			return nil, fmt.Errorf("skill %s: frontmatter has no description", name)
		}
		entry := &skills.Skill{URI: "skill://" + name + "/SKILL.md", Frontmatter: fm}
		var manifest []*skills.Resource
		err = fs.WalkDir(fsys, root, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			body, err := fs.ReadFile(fsys, p)
			if err != nil {
				return err
			}
			rel := strings.TrimPrefix(p, root+"/")
			f := skillFile{uri: "skill://" + name + "/" + rel, name: rel, mime: mimeFor(rel), body: body}
			if rel == "SKILL.md" {
				f.name, f.description = name, fm.Description()
			}
			c.files = append(c.files, f)
			manifest = append(manifest, &skills.Resource{
				URI:    f.uri,
				Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(body)),
				Size:   int64(len(body)),
			})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("skill %s: %w", name, err)
		}
		entry.Resources = skills.StaticResources(manifest...)
		// The SDK's own check parses the YAML and compares it with the entry,
		// so the small parser in frontmatter cannot drift from what a client
		// sees.
		if err := skills.VerifySkillMD(entry, md); err != nil {
			return nil, fmt.Errorf("skill %s: %w", name, err)
		}
		c.entries = append(c.entries, entry)
	}
	slices.SortFunc(c.entries, func(a, b *skills.Skill) int { return strings.Compare(a.URI, b.URI) })
	return c, nil
}

// frontmatter reads the flat "key: value" YAML block at the top of a
// SKILL.md. phial's skills use plain one-line scalars only; anything else
// fails the VerifySkillMD check in loadSkills.
func frontmatter(md []byte) (skills.Frontmatter, error) {
	rest, ok := bytes.CutPrefix(md, []byte("---\n"))
	if !ok {
		return nil, fmt.Errorf("SKILL.md must start with a --- frontmatter line")
	}
	block, _, ok := bytes.Cut(rest, []byte("\n---\n"))
	if !ok {
		return nil, fmt.Errorf("SKILL.md frontmatter has no closing --- line")
	}
	fm := skills.Frontmatter{}
	for _, line := range strings.Split(string(block), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("frontmatter line %q is not key: value", line)
		}
		fm[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return fm, nil
}

func mimeFor(name string) string {
	switch path.Ext(name) {
	case ".md":
		return "text/markdown"
	default:
		return "text/plain"
	}
}

// skillCapabilities are the server capabilities with the Skills extension
// declared. Logging is the SDK default that setting Capabilities replaces;
// tools and resources are added by the SDK from what is registered.
func skillCapabilities() *mcp.ServerCapabilities {
	caps := &mcp.ServerCapabilities{Logging: &mcp.LoggingCapabilities{}}
	caps.AddExtension(skills.ExtensionID, nil)
	return caps
}

// addSkills registers every skill file as a resource and the skills/list
// and skills/get handlers. It uses skills.AddHandlers rather than skills.Add
// only to set ttlMs: Add leaves it at 0, which marks every answer stale.
func addSkills(s *mcp.Server, c *skillCatalog) error {
	cache := mcp.Cacheable{TTLMs: int(skillTTL / time.Millisecond), CacheScope: "public"}
	for _, f := range c.files {
		s.AddResource(&mcp.Resource{URI: f.uri, Name: f.name, Description: f.description, MIMEType: f.mime, Size: int64(len(f.body))},
			func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				return &mcp.ReadResourceResult{
					Cacheable: cache,
					Contents:  []*mcp.ResourceContents{{URI: f.uri, MIMEType: f.mime, Text: string(f.body)}},
				}, nil
			})
	}
	byURI := map[string]*skills.Skill{}
	for _, e := range c.entries {
		byURI[e.URI] = e
	}
	return skills.AddHandlers(s, &skills.Handlers{
		List: func(_ context.Context, req *skills.ListSkillsRequest) (*skills.ListSkillsResult, error) {
			// The catalog is a handful of skills, so it is one page and
			// there is never a cursor to resume from.
			if req.Params.Cursor != "" {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid cursor"}
			}
			return &skills.ListSkillsResult{Cacheable: cache, Skills: c.entries}, nil
		},
		Get: func(_ context.Context, req *skills.GetSkillRequest) (*skills.GetSkillResult, error) {
			e := byURI[req.Params.URI]
			if e == nil {
				return nil, nil // the SDK answers -32602
			}
			return &skills.GetSkillResult{Cacheable: cache, Skill: e}, nil
		},
	}, &skills.ServerOptions{Limits: skills.BaselineLimits()})
}
