package main

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

var testGroup = types.NewJID("120363000000000000", types.GroupServer)

func statusEvent(chat types.JID, stanza string, msg *waE2E.Message) *events.Message {
	evt := &events.Message{RawMessage: msg}
	evt.Info.Chat = chat
	evt.Info.StanzaTag = stanza
	return evt.UnwrapRaw()
}

func TestClassifyGroupStatus(t *testing.T) {
	image := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg")}}
	wrap := func(m *waE2E.Message) *waE2E.FutureProofMessage { return &waE2E.FutureProofMessage{Message: m} }
	revoke := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("X")},
	}}
	reaction := &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}

	cases := map[string]struct {
		evt  *events.Message
		want groupStatusKind
	}{
		"envelope v2":                  {statusEvent(testGroup, "status", &waE2E.Message{GroupStatusMessageV2: wrap(image)}), groupStatusPost},
		"envelope v1":                  {statusEvent(testGroup, "message", &waE2E.Message{GroupStatusMessage: wrap(image)}), groupStatusPost},
		"stanza sem envelope":          {statusEvent(testGroup, "status", image), groupStatusPost},
		"status de texto":              {statusEvent(testGroup, "status", &waE2E.Message{Conversation: proto.String("oi")}), groupStatusPost},
		"mensagem comum":               {statusEvent(testGroup, "message", image), groupStatusNone},
		"reação a status":              {statusEvent(testGroup, "status", reaction), groupStatusAddOn},
		"autor apagou":                 {statusEvent(testGroup, "status", revoke), groupStatusAddOn},
		"autor apagou, com envelope":   {statusEvent(testGroup, "status", &waE2E.Message{GroupStatusMessageV2: wrap(revoke)}), groupStatusAddOn},
		"só distribuição de chave":     {statusEvent(testGroup, "status", &waE2E.Message{SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{}}), groupStatusAddOn},
		"mensagem nula":                {statusEvent(testGroup, "status", nil), groupStatusAddOn},
		"status fora de grupo":         {statusEvent(types.StatusBroadcastJID, "status", image), groupStatusNone},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := classifyGroupStatus(c.evt); got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestClassifyGroupStatusUnwrapsContent(t *testing.T) {
	evt := statusEvent(testGroup, "status", &waE2E.Message{GroupStatusMessageV2: &waE2E.FutureProofMessage{
		Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("legenda")}},
	}})
	classifyGroupStatus(evt)
	if evt.Message.GetImageMessage().GetCaption() != "legenda" {
		t.Fatal("o conteúdo do status deveria ficar em evt.Message")
	}
}

func TestRevokeExtraMarksGroupStatus(t *testing.T) {
	if revokeExtra(false).AdditionalNodes != nil {
		t.Fatal("revoke comum não pode levar a marcação de status")
	}
	nodes := revokeExtra(true).AdditionalNodes
	if nodes == nil || len(*nodes) != 1 {
		t.Fatal("revoke de status precisa de um nó meta")
	}
	n := (*nodes)[0]
	if n.Tag != "meta" || n.Attrs["is_group_status"] != "true" || n.Attrs["origin"] != "group_status" {
		t.Fatalf("nó inesperado: %v", n)
	}
}
