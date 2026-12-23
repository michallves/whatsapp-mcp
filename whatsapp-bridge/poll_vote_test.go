package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

type fakeSecrets struct {
	store.MsgSecretStore
	sender types.JID
}

func (f fakeSecrets) GetMessageSecret(_ context.Context, _, sender types.JID, id types.MessageID) ([]byte, types.JID, error) {
	if id != "P1" || sender != f.sender {
		return nil, types.EmptyJID, nil
	}
	return bytes.Repeat([]byte{7}, 32), f.sender, nil
}

func votePoll(t *testing.T, s *MessageStore, selectable uint32) {
	t.Helper()
	poll := &waE2E.PollCreationMessage{Name: proto.String("Q"), SelectableOptionsCount: proto.Uint32(selectable)}
	for _, n := range []string{"A", "B"} {
		poll.Options = append(poll.Options, &waE2E.PollCreationMessage_Option{OptionName: proto.String(n)})
	}
	if err := s.SavePoll("P1", "111@lid", "111", poll, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPollChoice(t *testing.T) {
	names := []string{"A", "B", "C"}
	if got, err := checkPollChoice(names, 0, []string{"A", "C", "A"}); err != nil || strings.Join(got, ",") != "A,C" {
		t.Fatalf("got %v %v", got, err)
	}
	if got, err := checkPollChoice(names, 1, nil); err != nil || len(got) != 0 {
		t.Fatalf("empty choice removes the vote: %v %v", got, err)
	}
	if _, err := checkPollChoice(names, 1, []string{"A", "B"}); err == nil {
		t.Fatal("two choices on a single choice poll must fail")
	}
	if _, err := checkPollChoice(names, 0, []string{"Z"}); err == nil {
		t.Fatal("unknown option must fail")
	}
}

func TestPollCreatorCandidates(t *testing.T) {
	pn, lid := types.NewJID("55", types.DefaultUserServer), types.NewJID("9", types.HiddenUserServer)
	group, contact := types.NewJID("1", types.GroupServer), types.NewJID("77", types.DefaultUserServer)
	if got, _ := pollCreatorCandidates(PollVoteRequest{FromMe: true}, contact, pn, lid); len(got) != 2 || got[0] != lid || got[1] != pn {
		t.Fatalf("own poll: %v", got)
	}
	if got, _ := pollCreatorCandidates(PollVoteRequest{}, contact, pn, lid); len(got) != 1 || got[0] != contact {
		t.Fatalf("direct chat: %v", got)
	}
	if _, err := pollCreatorCandidates(PollVoteRequest{}, group, pn, lid); err == nil {
		t.Fatal("group poll without a sender must fail")
	}
	if got, _ := pollCreatorCandidates(PollVoteRequest{SenderJID: "77@lid"}, group, pn, lid); len(got) != 1 || got[0].Server != types.HiddenUserServer {
		t.Fatalf("group poll: %v", got)
	}
}

func TestPollVoteIsReadableByTheOtherSide(t *testing.T) {
	creator, voter := types.NewJID("111", types.HiddenUserServer), types.NewJID("222", types.HiddenUserServer)
	ours := &whatsmeow.Client{Store: &store.Device{LID: voter, MsgSecrets: fakeSecrets{sender: creator}}}
	msg, err := ours.BuildPollVote(context.Background(), &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: creator, Sender: creator}, ID: "P1",
	}, []string{"B"})
	if err != nil {
		t.Fatal(err)
	}
	theirs := &whatsmeow.Client{Store: &store.Device{LID: voter, MsgSecrets: fakeSecrets{sender: creator}}}
	vote, err := theirs.DecryptPollVote(context.Background(), &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: creator, Sender: voter}}, Message: msg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := matchPollHashes([]string{"A", "B"}, vote.GetSelectedOptions()); strings.Join(got, ",") != "B" {
		t.Fatalf("got %v", got)
	}
}

func TestVotePollEndpointRefusals(t *testing.T) {
	s := newRichStore(t)
	votePoll(t, s, 1)
	mux := http.NewServeMux()
	registerPollVoteEndpoint(mux, func(h http.HandlerFunc) http.HandlerFunc { return h }, &whatsmeow.Client{Store: &store.Device{}}, s)
	for body, want := range map[string]int{
		`{"recipient":"111@lid"}`:                                       http.StatusBadRequest,
		`{"recipient":"111@lid","message_id":"nope","options":["A"]}`:   http.StatusNotFound,
		`{"recipient":"111@lid","message_id":"P1","options":["Z"]}`:     http.StatusBadRequest,
		`{"recipient":"111@lid","message_id":"P1","options":["A","B"]}`: http.StatusBadRequest,
		`{"recipient":"111@lid","message_id":"P1","options":["A"]}`:     http.StatusServiceUnavailable,
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/vote-poll", strings.NewReader(body)))
		if w.Code != want {
			t.Errorf("%s: got %d want %d (%s)", body, w.Code, want, w.Body.String())
		}
	}
}
