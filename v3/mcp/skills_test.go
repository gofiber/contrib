package mcp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/modelcontextprotocol/go-sdk/extensions/skills"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// skillOf returns the entry of a skill of the given name whose only file is its SKILL.md, and that file's content.
func skillOf(name string) (entry *skills.Skill, content string) { //nolint:nonamedreturns // the names tell the two apart
	uri := "skill://" + name + "/SKILL.md"
	content = "---\nname: " + name + "\ndescription: Says " + name + ".\n---\n# " + name + "\n"
	return &skills.Skill{
		URI:         uri,
		Frontmatter: skills.Frontmatter{"name": name, "description": "Says " + name + "."},
		Resources: skills.StaticResources(&skills.Resource{
			URI: uri, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content))), Size: int64(len(content)),
		}),
	}, content
}

// serveSkills serves a server that declares the SDK's Skills extension to a client of kind k that knows the
// extension's methods. A middleware in front stores the user of each request in a Local. register adds the server's
// skills before the client connects.
func serveSkills(t *testing.T, k clientKind, register func(srv *Server)) *mcp.ClientSession {
	t.Helper()
	capabilities := &mcp.ServerCapabilities{}
	capabilities.AddExtension(skills.ExtensionID, nil)
	srv := New(Config{Options: mcp.ServerOptions{Capabilities: capabilities}, Transport: mcp.StreamableHTTPOptions{Stateless: k.stateless}})
	register(srv)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", "alice")
		return c.Next()
	})
	app.All("/", srv.Handler())
	_, httpClient := serve(t, app)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	require.NoError(t, skills.AddMethods(client))
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: httpClient, DisableStandaloneSSE: true}
	session, err := client.Connect(context.Background(), transport, &mcp.ClientSessionOptions{ProtocolVersion: k.version})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	return session
}

// listSkills returns the URIs of the skills the server lists for session.
func listSkills(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	var uris []string
	for skill, err := range skills.List(context.Background(), session, nil, nil) {
		require.NoError(t, err)
		uris = append(uris, skill.URI)
	}
	return uris
}

// Test_Skills checks that the SDK's Skills extension is served through the handler to every kind of client: a
// catalog registered on the SDK's server is listed, a skill is found by its URI, and its content, which a Resource of
// this package serves with the request's Fiber context, matches the digest the catalog gives.
func Test_Skills(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			entry, content := skillOf("greeting")
			session := serveSkills(t, k, func(srv *Server) {
				Resource(srv, &mcp.Resource{URI: entry.URI, Name: "greeting", MIMEType: "text/markdown"},
					func(_ context.Context, c fiber.Ctx, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
						if c.Locals("user") != "alice" {
							return nil, ErrNoContext
						}
						return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "text/markdown", Text: content}}}, nil
					})
				require.NoError(t, skills.Add(srv.MCP(), []*skills.Skill{entry}, nil))
			})
			ctx := context.Background()
			require.Equal(t, []string{entry.URI}, listSkills(t, session))

			found, err := skills.Get(ctx, session, &skills.GetSkillParams{URI: entry.URI})
			require.NoError(t, err)
			require.Equal(t, "Says greeting.", found.Skill.Frontmatter.Description())
			read, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: found.Skill.URI})
			require.NoError(t, err)
			require.Len(t, read.Contents, 1)
			require.NoError(t, skills.VerifySkillMD(found.Skill, []byte(read.Contents[0].Text)))

			_, err = skills.Get(ctx, session, &skills.GetSkillParams{URI: "skill://unknown/SKILL.md"})
			require.Error(t, err)
		})
	}
}

// Test_Skills_Handlers checks that the handlers of a catalog that depends on the request get the request's Fiber
// context from FromContext, for every kind of client: each lists and finds the skills of the request's user. The
// skills' files are resources, which those handlers do not guard: a template serves them, which lists none of them,
// and its handler gives a user only the file of that user's skill.
func Test_Skills_Handlers(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			catalog := map[any]*skills.Skill{}
			catalog["alice"], _ = skillOf("for-alice")
			catalog["bob"], _ = skillOf("for-bob")
			skillFor := func(ctx context.Context) (*skills.Skill, error) {
				c, ok := FromContext(ctx)
				if !ok {
					return nil, ErrNoContext
				}
				return catalog[c.Locals("user")], nil
			}
			session := serveSkills(t, k, func(srv *Server) {
				ResourceTemplate(srv, &mcp.ResourceTemplate{URITemplate: "skill://{name}/SKILL.md", Name: "skills"},
					func(_ context.Context, c fiber.Ctx, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
						if skill := catalog[c.Locals("user")]; skill == nil || skill.URI != req.Params.URI {
							return nil, mcp.ResourceNotFoundError(req.Params.URI)
						}
						return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: "content"}}}, nil
					})
				require.NoError(t, skills.AddHandlers(srv.MCP(), &skills.Handlers{
					List: func(ctx context.Context, _ *skills.ListSkillsRequest) (*skills.ListSkillsResult, error) {
						skill, err := skillFor(ctx)
						if err != nil {
							return nil, err
						}
						return &skills.ListSkillsResult{Skills: []*skills.Skill{skill}}, nil
					},
					Get: func(ctx context.Context, req *skills.GetSkillRequest) (*skills.GetSkillResult, error) {
						skill, err := skillFor(ctx)
						if err != nil || skill == nil || skill.URI != req.Params.URI {
							return nil, err // a skill of another user is unknown to this one
						}
						return &skills.GetSkillResult{Skill: skill}, nil
					},
				}, nil))
			})
			ctx := context.Background()
			require.Equal(t, []string{"skill://for-alice/SKILL.md"}, listSkills(t, session))
			found, err := skills.Get(ctx, session, &skills.GetSkillParams{URI: "skill://for-alice/SKILL.md"})
			require.NoError(t, err)
			require.Equal(t, "for-alice", found.Skill.Frontmatter.Name())
			_, err = skills.Get(ctx, session, &skills.GetSkillParams{URI: "skill://for-bob/SKILL.md"})
			require.Error(t, err)

			read, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "skill://for-alice/SKILL.md"})
			require.NoError(t, err)
			require.Len(t, read.Contents, 1)
			_, err = session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "skill://for-bob/SKILL.md"})
			require.Error(t, err, "the file of another user's skill was read")
			listed, err := session.ListResources(ctx, nil)
			require.NoError(t, err)
			require.Empty(t, listed.Resources, "the files of the users' skills are listed to every client")
		})
	}
}
