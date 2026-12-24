package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"harness/internal/adapter"
	"harness/internal/engine"
	"harness/internal/server"
)

func TestChatQueueAPI(t *testing.T) {
	prompts := make(chan string, 8)
	env := setupTestServer(t, func(ctx context.Context, in adapter.MockTurnInput) (adapter.MockTurnOutput, error) {
		prompts <- in.Prompt
		<-ctx.Done()
		return adapter.MockTurnOutput{}, ctx.Err()
	})
	chat, err := env.eng.CreateChat(context.Background(), engine.CreateChatParams{Tier: "coder"})
	if err != nil {
		t.Fatal(err)
	}
	client := http.Client{Timeout: 5 * time.Second}
	api := func(method, path, body string, want int, out any) {
		t.Helper()
		req, err := http.NewRequest(method, env.baseURL+"/api/chats/"+chat.ID+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s status %d, want %d", method, path, resp.StatusCode, want)
		}
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
	wait := func(want string) {
		t.Helper()
		select {
		case got := <-prompts:
			if got != want {
				t.Fatalf("got prompt %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing prompt", want)
		}
	}
	api("POST", "/messages", `{"text":"bad","message_id":"../bad"}`, 400, nil)
	var receipt engine.ChatMessageReceipt
	api("POST", "/messages", `{"message":"first"}`, 202, &receipt)
	if receipt.MessageID == "" || receipt.Status != "started" || receipt.QueuedMessages == nil {
		t.Fatal(receipt)
	}
	wait("first")
	first := receipt.MessageID
	for _, id := range []string{"a", "b", "c", "b"} {
		api("POST", "/messages", `{"message_id":"`+id+`","text":"`+id+`"}`, 202, &receipt)
	}
	if receipt.Status != "queued" || receipt.Position != 2 || len(receipt.QueuedMessages) != 3 {
		t.Fatal(receipt)
	}
	var detail server.ChatDetailResponse
	api("GET", "", "", 200, &detail)
	if !detail.Active || detail.ActiveMessageID != first || len(detail.QueuedMessages) != 3 || detail.QueuedMessages[2].Text != "c" {
		t.Fatal(detail)
	}
	api("DELETE", "/queue/b", "", 200, &receipt)
	if len(receipt.QueuedMessages) != 2 {
		t.Fatal(receipt)
	}
	api("DELETE", "/queue/b", "", 404, nil)
	api("POST", "/queue/c/promote", "", 200, nil)
	wait("c")
	api("DELETE", "/queue/c", "", 404, nil)
	api("POST", "/cancel?message_id="+first, "", 200, nil)
	api("POST", "/messages", `{"text":"rush","message_id":"d","interrupt":true}`, 202, nil)
	wait("rush")
	api("POST", "/cancel", "", 200, nil)
	wait("a")
	_, live, closeStream, err := env.st.SubscribeChat(chat.ID, detail.LastSeq)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStream()
	api("POST", "/cancel", "", 200, nil)
	select {
	case <-live:
	case <-time.After(5 * time.Second):
		t.Fatal("missing terminal event")
	}
	api("GET", "", "", 200, &detail)
	if detail.Active || detail.ActiveMessageID != "" || detail.QueuedMessages == nil || len(detail.QueuedMessages) != 0 {
		t.Fatal(detail)
	}
	counts := map[string]int{}
	for _, ev := range detail.Events {
		counts[ev.Type]++
		if ev.Type == "turn_cancelled" {
			var p struct {
				Reason string
				ID     string `json:"message_id"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				t.Fatal(err)
			}
			want := "user_cancelled"
			if p.ID == first || p.ID == "c" {
				want = "interrupted"
			}
			if p.Reason != want {
				t.Fatalf("cancel %s: %s", p.ID, p.Reason)
			}
		}
	}
	for kind, n := range map[string]int{"chat_message_queued": 5, "chat_message_started": 4, "chat_message_cancelled": 1, "chat_message_promoted": 1, "turn_cancelled": 4, "turn_failed": 0} {
		if counts[kind] != n {
			t.Fatalf("expected %d %s, got %v", n, kind, counts)
		}
	}
}
