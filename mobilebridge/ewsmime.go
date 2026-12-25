package mobilebridge

import (
	"encoding/json"
	"net/mail"
)

// ewsMessage is a message for Exchange's CreateItem (SendAndSaveCopy), as Godwit's EWS sender sends one: the
// document without a Bcc header, and the Bcc addresses beside it, which go as BccRecipients so they are never written
// into the copy the recipients or Sent Items get.
type ewsMessage struct {
	// MIME is the document, base64 in JSON.
	MIME []byte   `json:"mime"`
	BCC  []string `json:"bcc"`
}

// ComposeEWSMessage is the document Submit would send for messageJSON from sender, checked the same way, for an
// Exchange mailbox read over EWS: without the Bcc header, the Bcc addresses listed apart.
func ComposeEWSMessage(sender string, messageJSON string) (string, error) {
	message, err := decodeGraphMessage(messageJSON)
	if err != nil {
		return "", err
	}
	if message.FromAddress != "" {
		sender = message.FromAddress
	}
	raw, _, _, err := composeSubmission(sender, message, false)
	if err != nil {
		return "", err
	}
	out := ewsMessage{MIME: raw, BCC: []string{}}
	if message.BCC != "" {
		// composeSubmission parsed the same header already; a failure here cannot happen, and is refused alike.
		addresses, err := mail.ParseAddressList(message.BCC)
		if err != nil {
			return "", newError(CodeInvalidArgument, "invalid outgoing message")
		}
		for _, address := range addresses {
			out.BCC = append(out.BCC, address.Address)
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", newError(CodeInternal, "encode message")
	}
	return string(encoded), nil
}
