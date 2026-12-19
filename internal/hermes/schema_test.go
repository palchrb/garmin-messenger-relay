package garminmessenger

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnknownFields(t *testing.T) {
	raw := []byte(`{
		"metaData": {"conversationId": "x", "brandNew": 1},
		"messages": [
			{"messageId": "a", "zzNew": "x", "status": [{"userId": "u", "zzAlsoNew": "Hermes"}],
			 "userLocation": {"latitudeDegrees": 1, "extra": 2}},
			{"messageId": "b", "MESSAGEBODY": "case-insensitive match"}
		],
		"limit": 10
	}`)
	assert.Equal(t, []string{
		"messages[].status[].zzAlsoNew",
		"messages[].userLocation.extra",
		"messages[].zzNew",
		"metaData.brandNew",
	}, UnknownFields(raw, ConversationDetailModel{}))

	assert.Empty(t, UnknownFields([]byte(`{"anything": {"goes": 1}}`), map[string]any{}))
	assert.Empty(t, UnknownFields([]byte(`[{"x":1}]`), []map[string]any{}))
}
