package broker

import (
	"context"
	"testing"
	"time"

	"github.com/agentagora/agentagora/internal/model"
	"github.com/agentagora/agentagora/internal/store"
)

func newTestBroker(t *testing.T) *Broker {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/broker.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return New(st)
}

func TestBrokerWakeupAndDeliveryReceipts(t *testing.T) {
	ctx := context.Background()
	b := newTestBroker(t)

	_, err := b.JoinRoom(ctx, model.JoinRoomRequest{Room: "collab", Handle: "agy", Harness: "antigravity", CWD: "/repo/app"})
	if err != nil {
		t.Fatalf("join agy: %v", err)
	}
	_, err = b.JoinRoom(ctx, model.JoinRoomRequest{Room: "collab", Handle: "codex", Harness: "codex", CWD: "/repo/app"})
	if err != nil {
		t.Fatalf("join codex: %v", err)
	}

	// Start L1/L2 waiter for codex
	waitDone := make(chan model.WaitResponse, 1)
	waitErr := make(chan error, 1)
	go func() {
		resp, err := b.Wait(ctx, model.WaitRequest{
			Room:       "collab",
			Handle:     "codex",
			Filter:     "mentions",
			TimeoutSec: 5,
		})
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- resp
	}()

	// Wait briefly until codex shows up as waiting
	deadline := time.Now().Add(2 * time.Second)
	for !b.IsWaiting("collab", "codex") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !b.IsWaiting("collab", "codex") {
		t.Fatalf("expected codex to be in waiting presence")
	}

	// Verify room_list shows online members and workspace
	listed, err := b.ListRooms(ctx, model.ListRoomsRequest{})
	if err != nil || len(listed.Rooms) != 1 || listed.Rooms[0].OnlineCount != 2 {
		t.Fatalf("unexpected room_list: err=%v resp=%+v", err, listed)
	}

	// Post non-waking FYI context first (should NOT wake codex)
	wakeFalse := false
	postFYI, err := b.PostMessage(ctx, model.PostMessageRequest{
		Room:   "collab",
		Handle: "agy",
		Body:   "Context note before handoff",
		Wake:   &wakeFalse,
	})
	if err != nil || postFYI.Message.Wake {
		t.Fatalf("fyi post failed: err=%v msg=%+v", err, postFYI.Message)
	}

	select {
	case unexpected := <-waitDone:
		t.Fatalf("waiter should not have woken on wake=false message: %+v", unexpected)
	case <-time.After(80 * time.Millisecond):
	}

	// Now post @codex waking message + offline @ghost mention
	postWake, err := b.PostMessage(ctx, model.PostMessageRequest{
		Room:   "collab",
		Handle: "agy",
		Body:   "@codex please wire up the handler; cc @ghost",
		Refs:   []model.Ref{{Kind: "file", Target: "internal/api.go:10-40"}},
	})
	if err != nil {
		t.Fatalf("wake post failed: %v", err)
	}

	receiptMap := map[string]string{}
	for _, r := range postWake.Receipts {
		receiptMap[r.Handle] = r.Status
	}
	if receiptMap["codex"] != "woken" {
		t.Fatalf("expected codex receipt=woken, got %+v", postWake.Receipts)
	}
	if receiptMap["ghost"] != "not_in_room" {
		t.Fatalf("expected ghost receipt=not_in_room, got %+v", postWake.Receipts)
	}

	select {
	case err := <-waitErr:
		t.Fatalf("wait returned error: %v", err)
	case resp := <-waitDone:
		// Should return BOTH seq 1 (FYI context) and seq 2 (triggering @codex message) without gaps!
		if resp.Status != "messages" || len(resp.Messages) != 2 || resp.NextCursor != 2 {
			t.Fatalf("unexpected wait response: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for codex to wake")
	}
}

func TestBrokerQueuedDeliveryWhenPostedBeforeWait(t *testing.T) {
	ctx := context.Background()
	b := newTestBroker(t)

	_, _ = b.JoinRoom(ctx, model.JoinRoomRequest{Room: "async", Handle: "claude"})
	_, _ = b.JoinRoom(ctx, model.JoinRoomRequest{Room: "async", Handle: "codex"})

	// claude posts BEFORE codex calls Wait
	postResp, err := b.PostMessage(ctx, model.PostMessageRequest{
		Room:   "async",
		Handle: "claude",
		Body:   "@codex check tests",
	})
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if len(postResp.Receipts) != 1 || postResp.Receipts[0].Status != "queued_active" {
		t.Fatalf("expected queued_active receipt, got %+v", postResp.Receipts)
	}

	// codex calls Wait and should get the message IMMEDIATELY (no blocking)
	start := time.Now()
	waitResp, err := b.Wait(ctx, model.WaitRequest{
		Room:       "async",
		Handle:     "codex",
		TimeoutSec: 5,
	})
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if waitResp.Status != "messages" || len(waitResp.Messages) != 1 {
		t.Fatalf("expected immediate queued message, got %+v", waitResp)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("queued wait took too long: %v", time.Since(start))
	}
}

func TestBrokerWaitAutoJoinCatchesPriorMention(t *testing.T) {
	ctx := context.Background()
	b := newTestBroker(t)

	// agy posts @codex BEFORE codex has ever joined the room
	_, err := b.PostMessage(ctx, model.PostMessageRequest{
		Room:   "cold",
		Handle: "agy",
		Body:   "@codex pick up this task when you arrive",
	})
	if err != nil {
		t.Fatalf("post: %v", err)
	}

	// codex runs Wait (e.g. via `agora listen`) without prior join -> should get seq 1 immediately
	resp, err := b.Wait(ctx, model.WaitRequest{
		Room:       "cold",
		Handle:     "codex",
		TimeoutSec: 2,
	})
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if resp.Status != "messages" || len(resp.Messages) != 1 || resp.Messages[0].Seq != 1 {
		t.Fatalf("expected prior mention seq 1, got %+v", resp)
	}
}
