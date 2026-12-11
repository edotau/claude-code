package reach_test

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

var (
	benchMatrix = reach.MatrixInput{
		Schema: reach.MatrixSchema,
		Profiles: []reach.ProfileRef{
			{Provider: route.ProviderDatabricks, Profile: "prod-east", Host: "east.cloud.databricks.com", Auth: reach.AuthOAuth},
			{Provider: route.ProviderDatabricks, Profile: "prod-west", Host: "west.cloud.databricks.com", Auth: reach.AuthOAuth},
			{Provider: route.ProviderAIGateway, Profile: "gw-prod", Host: "gw.cloud.databricks.com", Auth: reach.AuthOAuth},
			{Provider: route.ProviderAIGateway, Profile: "gw-dev", Host: "gw-dev.cloud.databricks.com", Auth: reach.AuthOAuth},
		},
		Models: []route.ModelID{
			"claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5",
			"gpt-5-4", "gpt-6-2-astra", "gemini-3-1-pro", "gemini-4-carbon",
			"system.ai.claude-fable-5-2", "system.ai.gemini-4-argon", "qwen4-35b-a3b",
		},
	}
	benchCheck = reach.Check{
		Schema:     reach.MatrixSchema,
		Cell:       reach.Cell{Provider: route.ProviderDatabricks, Profile: "prod-east", Host: "east.cloud.databricks.com", Auth: reach.AuthOAuth, Group: reach.GroupServing, Model: "claude-sonnet-4-6"},
		Served:     "databricks-claude-sonnet-4-6",
		Wire:       route.WireAnthropic,
		Endpoint:   "https://east.cloud.databricks.com/serving-endpoints",
		Status:     reach.CheckOK,
		HTTPStatus: 200,
		CheckedAt:  time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC),
	}
)

func BenchmarkMatrixInputComplete(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if err := benchMatrix.Complete(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCheckComplete(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if err := benchCheck.Complete(); err != nil {
			b.Fatal(err)
		}
	}
}
