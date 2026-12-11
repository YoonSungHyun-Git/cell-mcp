package registry

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/YoonSungHyun-Git/cell-mcp/internal/config"
)

func TestSemanticRouterRanksIntentAcrossLargeCatalog(t *testing.T) {
	reg := New(NewSemanticRouter(config.RoutingModeSemantic, nil))

	reg.ReplaceServerToolsWithTags("github", []string{"git", "scm"}, []*mcp.Tool{
		{
			Name:        "createPullRequest",
			Description: "Open a new pull request on a GitHub repository",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"branch": map[string]any{"type": "string", "description": "Source git branch name"},
					"title":  map[string]any{"type": "string", "description": "Pull request title"},
				},
			},
		},
		{
			Name:        "list_issues",
			Description: "List open bug reports and issues in a repository",
		},
	})

	reg.ReplaceServerToolsWithTags("postgres", []string{"database", "sql"}, []*mcp.Tool{
		{
			Name:        "query",
			Description: "Execute a read-only SQL SELECT query against PostgreSQL",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sql": map[string]any{"type": "string", "description": "SQL statement"},
				},
			},
		},
	})

	reg.ReplaceServerToolsWithTags("weather", []string{"forecast"}, []*mcp.Tool{
		{
			Name:        "get_forecast",
			Description: "도시의 현재 날씨와 주간 일기예보를 조회합니다",
		},
	})

	// 1. CamelCase + schema parameter intent matching.
	res1 := reg.RankTools(context.Background(), "open pull request from git branch", "", 2)
	if len(res1) == 0 || res1[0].Entry.QualifiedName != "github__createPullRequest" {
		t.Fatalf("expected github__createPullRequest first, got %+v", res1)
	}

	// 2. Database SQL intent matching.
	res2 := reg.RankTools(context.Background(), "run sql query on database", "", 2)
	if len(res2) == 0 || res2[0].Entry.QualifiedName != "postgres__query" {
		t.Fatalf("expected postgres__query first, got %+v", res2)
	}

	// 3. Korean multilingual intent matching via Unicode tokens + char 3-grams.
	res3 := reg.RankTools(context.Background(), "날씨 일기예보 조회", "", 2)
	if len(res3) == 0 || res3[0].Entry.QualifiedName != "weather__get_forecast" {
		t.Fatalf("expected weather__get_forecast first, got %+v", res3)
	}

	// 4. Server filter restricts candidates cleanly.
	res4 := reg.RankTools(context.Background(), "issue", "github", 5)
	if len(res4) != 1 || res4[0].Entry.QualifiedName != "github__list_issues" {
		t.Fatalf("expected only github__list_issues, got %+v", res4)
	}
}
