package main

import (
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type groupStatusKind int

const (
	groupStatusNone  groupStatusKind = iota // mensagem comum
	groupStatusPost                         // alguém publicou um status no grupo
	groupStatusAddOn                        // reação, exclusão etc. sobre um status existente
)

// classifyGroupStatus diz se o evento é um status publicado no grupo. Quando o
// conteúdo vem dentro de groupStatusMessageV2/groupStatusMessage, ele passa a
// ficar em evt.Message, como o UnwrapRaw faz com os outros envelopes (o
// whatsmeow ainda não trata esses dois).
func classifyGroupStatus(evt *events.Message) groupStatusKind {
	if evt.Info.Chat.Server != types.GroupServer {
		return groupStatusNone
	}
	inner := evt.Message.GetGroupStatusMessageV2().GetMessage()
	if inner == nil {
		inner = evt.Message.GetGroupStatusMessage().GetMessage()
	}
	if inner != nil {
		evt.Message = events.UnwrapMessage(inner)
	} else if evt.Info.StanzaTag != "status" {
		return groupStatusNone
	}
	if !hasStatusContent(evt.Message) {
		return groupStatusAddOn
	}
	return groupStatusPost
}

// hasStatusContent lista o que pode ser publicado como status. É uma lista do
// que entra (e não do que sai) para que um tipo desconhecido nunca seja apagado
// por engano.
func hasStatusContent(msg *waE2E.Message) bool {
	return msg.GetImageMessage() != nil ||
		msg.GetVideoMessage() != nil ||
		msg.GetPtvMessage() != nil ||
		msg.GetAudioMessage() != nil ||
		msg.GetStickerMessage() != nil ||
		msg.GetDocumentMessage() != nil ||
		msg.GetExtendedTextMessage() != nil ||
		msg.GetConversation() != ""
}

// revokeExtra monta os parâmetros do envio de um revoke. Para status de grupo o
// servidor exige o nó <meta>: sem ele o revoke é aceito, mas o status continua
// visível para todos (WhiskeySockets/Baileys#2903).
func revokeExtra(groupStatus bool) whatsmeow.SendRequestExtra {
	if !groupStatus {
		return whatsmeow.SendRequestExtra{}
	}
	return whatsmeow.SendRequestExtra{AdditionalNodes: &[]waBinary.Node{{
		Tag:   "meta",
		Attrs: waBinary.Attrs{"is_group_status": "true", "origin": "group_status"},
	}}}
}
