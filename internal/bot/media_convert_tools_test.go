package bot

import (
	"context"
	"strings"
	"testing"

	"github.com/mmionya/nyande-bot/internal/llm"
	"github.com/mmionya/nyande-bot/internal/telegram"
)

func TestMediaConvertToolsMissingAttachmentAndSingleAttempt(t *testing.T) {
	b := &Bot{}
	msg := &telegram.Message{MessageID: 10, Chat: telegram.Chat{ID: -1001, Type: "supergroup"}}
	ctx := context.Background()

	tools := []struct {
		name string
		tool llm.Tool
	}{
		{"convert_to_round", b.roundTool(msg, nil, nil)},
		{"convert_to_voice", b.voiceTool(msg, nil, nil)},
		{"convert_to_audio", b.audioTool(msg, nil, nil)},
	}

	for _, tc := range tools {
		t.Run(tc.name, func(t *testing.T) {
			if tc.tool.Name != tc.name || strings.TrimSpace(tc.tool.Description) == "" {
				t.Fatalf("unexpected tool metadata: %+v", tc.tool)
			}
			first, err := tc.tool.Execute(ctx, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(strings.ToLower(first), "failed") {
				t.Fatalf("expected failure message when no media attached, got: %q", first)
			}
			second, err := tc.tool.Execute(ctx, nil)
			if err != nil {
				t.Fatalf("unexpected error on second attempt: %v", err)
			}
			if !strings.Contains(strings.ToLower(second), "already attempted") {
				t.Fatalf("expected single-attempt guard, got: %q", second)
			}
		})
	}
}
