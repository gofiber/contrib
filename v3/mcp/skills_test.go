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

// Test_Skills checks that the SDK's Skills extension is served to every kind of client, with a catalog that is the same
// for everyone and with handlers that list and find the skill of the call's user, which they get from FromContext. The
// skills' files are resources, which the catalog does not guard: a template serves them, which lists none of them, and
// its handler gives a user only the file of that user's skill.
func Test_Skills(t *testing.T) {
	t.Parallel()
	own, content := skillOf("own")
	eachKind(t, func(t *testing.T, k clientKind) {
		for _, perUser := range []bool{false, true} {
			capabilities := &mcp.ServerCapabilities{}
			capabilities.AddExtension(skills.ExtensionID, nil)
			srv := k.server(Config{Options: mcp.ServerOptions{Capabilities: capabilities}})
			ResourceTemplate(srv, &mcp.ResourceTemplate{URITemplate: "skill://{name}/SKILL.md", Name: "skills"},
				func(_ context.Context, c fiber.Ctx, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
					if describe(c) != k.described() || req.Params.URI != own.URI {
						return nil, mcp.ResourceNotFoundError(req.Params.URI)
					}
					return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: content}}}, nil
				})
			skillOfUser := func(ctx context.Context) *skills.Skill {
				if c, ok := FromContext(ctx); ok && describe(c) == k.described() {
					return own
				}
				return nil
			}
			if perUser {
				require.NoError(t, skills.AddHandlers(srv.MCP(), &skills.Handlers{
					List: func(ctx context.Context, _ *skills.ListSkillsRequest) (*skills.ListSkillsResult, error) {
						return &skills.ListSkillsResult{Skills: []*skills.Skill{skillOfUser(ctx)}}, nil
					},
					Get: func(ctx context.Context, req *skills.GetSkillRequest) (*skills.GetSkillResult, error) {
						if skill := skillOfUser(ctx); skill != nil && skill.URI == req.Params.URI {
							return &skills.GetSkillResult{Skill: skill}, nil
						}
						return nil, nil //nolint:nilnil // a skill of another user is unknown to this one
					},
				}, nil))
			} else {
				require.NoError(t, skills.Add(srv.MCP(), []*skills.Skill{own}, nil))
			}
			client := testClient(nil)
			require.NoError(t, skills.AddMethods(client))
			session, _ := k.connect(t, srv, client)

			ctx := context.Background()
			var listed []string
			for skill, err := range skills.List(ctx, session, nil, nil) {
				require.NoError(t, err)
				listed = append(listed, skill.URI)
			}
			require.Equal(t, []string{own.URI}, listed)
			found, err := skills.Get(ctx, session, &skills.GetSkillParams{URI: own.URI})
			require.NoError(t, err)
			read, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: found.Skill.URI})
			require.NoError(t, err)
			require.NoError(t, skills.VerifySkillMD(found.Skill, []byte(read.Contents[0].Text)))

			_, err = skills.Get(ctx, session, &skills.GetSkillParams{URI: "skill://other/SKILL.md"})
			require.Error(t, err)
			_, err = session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "skill://other/SKILL.md"})
			require.Error(t, err)
			resources, err := session.ListResources(ctx, nil)
			require.NoError(t, err)
			require.Empty(t, resources.Resources, "the files of the users' skills are listed to every client")
		}
	})
}
