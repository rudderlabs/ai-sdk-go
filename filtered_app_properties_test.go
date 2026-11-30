package rudderstackai

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/rudderlabs/ai-sdk-go/internal/capture"
)

func TestFilteredAppPropertiesSkipWalk(t *testing.T) {
	kind := os.Getenv("AI137_FILTERED_PROPERTY")
	if kind == "" {
		for _, kind := range []string{"capture", "reserved", "owned", "action_capture", "action_type"} {
			t.Run(kind, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFilteredAppPropertiesSkipWalk$")
				cmd.Env = append(os.Environ(), "AI137_FILTERED_PROPERTY="+kind)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("filtered graph traversal did not finish: %v (%v)\n%s", err, ctx.Err(), out)
				}
			})
		}
		return
	}
	var graph any = map[string]any{"leaf": true}
	for range 32 {
		graph = map[string]any{"left": graph, "right": graph}
	}
	key := map[string]string{"capture": "prompt_text", "reserved": "interaction_id", "owned": "custom_owned", "action_capture": "feedback_text", "action_type": "card_kind"}[kind]
	app := map[string]any{key: graph, "keep": "x"}
	app["self"] = app
	var got map[string]any
	if kind == "action_capture" || kind == "action_type" {
		r := setupAI(t, WithServerFeedback(true), WithCaptureContent(kind == "action_type"))
		TrackAction(context.Background(), TrackActionOptions{UserID: "u", InteractionID: "i", ConversationID: "c", ActionType: ActionCopiedResponse, ActionDetails: app})
		if len(r.all()) != 1 {
			t.Fatal("action event lost")
		}
		got = r.all()[0].Properties["action_details"].(map[string]any)
	} else {
		got = customProperties(app, capture.Resolve(), map[string]any{"custom_owned": true})
	}
	if len(got) != 1 || got["keep"] != "x" {
		t.Fatalf("filtered properties or supplying root changed: %v", got)
	}
}
