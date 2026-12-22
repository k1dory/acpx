package acpv2

import (
	"encoding/json"

	acp "github.com/caelis-labs/acp-go-sdk"
)

// messageID is the message a successful session/prompt response names.
func messageID(r acp.RPCResponse) string {
	var p struct {
		MessageID string `json:"messageId"`
	}
	if r.Error != nil || json.Unmarshal(r.Result, &p) != nil {
		return ""
	}
	return p.MessageID
}
