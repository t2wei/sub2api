package service

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/stretchr/testify/require"
)

func TestNormalizeOpenAIMessagesDispatchModelConfig(t *testing.T) {
	t.Parallel()

	cfg := normalizeOpenAIMessagesDispatchModelConfig(OpenAIMessagesDispatchModelConfig{
		OpusMappedModel:   " gpt-5.4-high ",
		SonnetMappedModel: "gpt-5.3-codex",
		HaikuMappedModel:  " gpt-5.4-mini-medium ",
		ExactModelMappings: map[string]string{
			" claude-sonnet-4-5-20250929 ": " gpt-5.2-high ",
			"":                             "gpt-5.4",
			"claude-opus-4-6":              " ",
		},
	})

	require.Equal(t, "gpt-5.4", cfg.OpusMappedModel)
	require.Equal(t, "gpt-5.3-codex", cfg.SonnetMappedModel)
	require.Equal(t, "gpt-5.4-mini", cfg.HaikuMappedModel)
	require.Equal(t, map[string]string{
		"claude-sonnet-4-5-20250929": "gpt-5.2",
	}, cfg.ExactModelMappings)
}

func TestGroupResolveMessagesDispatchModel_GrokRequiresCrossClientMapping(t *testing.T) {
	original := xai.RuntimeModelMappingOptions()
	t.Cleanup(func() { xai.SetRuntimeModelMappingOptions(original) })
	group := &Group{Platform: PlatformGrok}

	xai.SetRuntimeModelMappingOptions(xai.ModelMappingOptions{})
	require.Empty(t, group.ResolveMessagesDispatchModel("claude-sonnet-4-5"))

	xai.SetRuntimeModelMappingOptions(xai.ModelMappingOptions{
		DefaultText:          "grok-build-0.1",
		EnableCrossClientMap: true,
	})
	require.Equal(t, "grok-build-0.1", group.ResolveMessagesDispatchModel("claude-sonnet-4-5"))
	require.Equal(t, "grok-build-0.1", group.ResolveMessagesDispatchModel("claude-opus-4-6"))
	require.Equal(t, "grok-build-0.1", group.ResolveMessagesDispatchModel("claude-haiku-4-5"))
	require.Empty(t, group.ResolveMessagesDispatchModel("grok"))
	require.Empty(t, group.ResolveMessagesDispatchModel("gpt-5.3-codex"))
}

func TestSanitizeGroupMessagesDispatchFields_ClearsNonOpenAIPlatform(t *testing.T) {
	t.Parallel()

	group := &Group{
		Platform:              PlatformAnthropic,
		AllowMessagesDispatch: true,
		DefaultMappedModel:    "gpt-5.6-sol",
		MessagesDispatchModelConfig: OpenAIMessagesDispatchModelConfig{
			SonnetMappedModel: "gpt-5.3-codex",
			ExactModelMappings: map[string]string{
				"claude-fable-5": "gpt-5.6-sol",
			},
		},
	}

	sanitizeGroupMessagesDispatchFields(group)

	require.False(t, group.AllowMessagesDispatch)
	require.Empty(t, group.DefaultMappedModel)
	require.Equal(t, OpenAIMessagesDispatchModelConfig{}, group.MessagesDispatchModelConfig)
}

// [OXSCI] P198 T4: a composite group keeps its Messages dispatch mapping, the
// mapping a Claude model takes when the group has no Claude accounts.
func TestSanitizeGroupMessagesDispatchFields_PreservesCompositeDispatchConfig(t *testing.T) {
	t.Parallel()

	config := OpenAIMessagesDispatchModelConfig{
		SonnetMappedModel: "gpt-5.3-codex",
		ExactModelMappings: map[string]string{
			"claude-fable-5": "gpt-5.6-sol",
		},
	}
	group := &Group{
		Platform:                    PlatformComposite,
		AllowMessagesDispatch:       true,
		DefaultMappedModel:          "gpt-5.6-sol",
		MessagesDispatchModelConfig: config,
	}

	sanitizeGroupMessagesDispatchFields(group)

	require.True(t, group.AllowMessagesDispatch)
	require.Equal(t, "gpt-5.6-sol", group.DefaultMappedModel)
	require.Equal(t, config, group.MessagesDispatchModelConfig)
}

// [OXSCI] P198 T9: the family defaults are GPT-6 (P198 T6 #119).
func TestGroupResolveMessagesDispatchModel_GPT6FamilyDefaults(t *testing.T) {
	t.Parallel()

	for _, platform := range []string{PlatformOpenAI, PlatformComposite} {
		group := &Group{Platform: platform}
		require.Equal(t, "gpt-6.2-astra", group.ResolveMessagesDispatchModel("claude-opus-4-6"), platform)
		require.Equal(t, "gpt-6.2-astra", group.ResolveMessagesDispatchModel("claude-opus-5-5"), platform)
		require.Equal(t, "gpt-6.2-sol", group.ResolveMessagesDispatchModel("claude-sonnet-4-5-20250929"), platform)
		require.Equal(t, "gpt-6-luna", group.ResolveMessagesDispatchModel("claude-haiku-4-5-20251001"), platform)
		require.Empty(t, group.ResolveMessagesDispatchModel("gpt-6.2-sol"), platform)
	}

	configured := &Group{Platform: PlatformOpenAI, MessagesDispatchModelConfig: OpenAIMessagesDispatchModelConfig{
		OpusMappedModel:   "gpt-6.1-sol",
		SonnetMappedModel: "gpt-6-sol",
		HaikuMappedModel:  "gpt-5.4-mini",
	}}
	require.Equal(t, "gpt-6.1-sol", configured.ResolveMessagesDispatchModel("claude-opus-4-6"))
	require.Equal(t, "gpt-6-sol", configured.ResolveMessagesDispatchModel("claude-sonnet-4-5"))
	require.Equal(t, "gpt-5.4-mini", configured.ResolveMessagesDispatchModel("claude-haiku-4-5"))
}
