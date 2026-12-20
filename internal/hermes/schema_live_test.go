//go:build live

// Live schema check: fetches every read-only Hermes endpoint as raw JSON and
// reports fields the Go models do not decode. Needs a saved session:
//
//	GARMIN_LIVE_SESSION_DIR=... go test -tags live -run LiveSchema -v ./internal/hermes/
//
// It sends nothing and changes nothing. Message/DeviceMetadata is a POST, but
// only a query.
package garminmessenger

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLiveSchema(t *testing.T) {
	dir := os.Getenv("GARMIN_LIVE_SESSION_DIR")
	if dir == "" {
		t.Skip("set GARMIN_LIVE_SESSION_DIR to a directory with a saved Garmin session")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	auth := NewHermesAuth(WithSessionDir(dir))
	require.NoError(t, auth.Resume(ctx))
	api := NewHermesAPI(auth)

	var missing []string
	check := func(name string, raw json.RawMessage, model any) {
		t.Helper()
		if err := json.Unmarshal(raw, reflect.New(reflect.TypeOf(model)).Interface()); err != nil {
			missing = append(missing, name+": decode: "+err.Error())
		}
		unknown := UnknownFields(raw, model)
		if len(unknown) == 0 {
			t.Logf("%-40s ok (%d bytes)", name, len(raw))
			return
		}
		t.Logf("%-40s MISSING %v", name, unknown)
		for _, u := range unknown {
			missing = append(missing, name+": "+u)
		}
	}
	get := func(path string, q url.Values, version string) json.RawMessage {
		t.Helper()
		var raw json.RawMessage
		require.NoError(t, api.doGet(ctx, path, q, version, &raw), path)
		return raw
	}

	since := url.Values{"Limit": {"100"}, "AfterDate": {time.Now().AddDate(-10, 0, 0).Format(time.RFC3339)}}
	raw := get("Conversation/Updated", since, "1.0")
	check("GET Conversation/Updated", raw, GetConversationsModel{})
	var convs GetConversationsModel
	require.NoError(t, json.Unmarshal(raw, &convs))

	var ids []SimpleCompoundMessageId
	for _, c := range convs.Conversations {
		raw := get("Conversation/Details/"+c.ConversationID.String(), url.Values{"Limit": {"100"}}, "2.0")
		check("GET Conversation/Details", raw, ConversationDetailModel{})
		var d ConversationDetailModel
		require.NoError(t, json.Unmarshal(raw, &d))
		for _, m := range d.Messages {
			ids = append(ids, SimpleCompoundMessageId{MessageID: m.MessageID, ConversationID: c.ConversationID})
		}
		check("GET Conversation/Members", get("Conversation/Members/"+c.ConversationID.String(), nil, "1.0"), []UserInfoModel{})
	}
	check("GET Conversation/Muted", get("Conversation/Muted", nil, "1.0"), []ConversationMuteDetailModel{})
	check("GET Status/Updated", get("Status/Updated", since, "1.0"), GetUpdatedStatusesResponse{})
	check("GET NetworkInfo/Properties", get("NetworkInfo/Properties", nil, "1.0"), NetworkPropertiesResponse{})

	// Untyped endpoints: show what they hold.
	for _, p := range []string{"UserInfo/Capabilities", "UserInfo/BlockedUsers"} {
		t.Logf("%-40s %s", "GET "+p, get(p, nil, "1.0"))
	}
	regs, err := auth.GetRegistrations(ctx)
	require.NoError(t, err)
	keys := map[string][]string{}
	for k, v := range regs {
		if list, ok := v.([]any); ok && len(list) > 0 {
			if obj, ok := list[0].(map[string]any); ok {
				for kk := range obj {
					keys[k] = append(keys[k], kk)
				}
			}
		} else {
			keys[k] = nil
		}
	}
	t.Logf("%-40s keys %v", "GET Registration", keys)

	if len(ids) > 0 {
		var raw json.RawMessage
		require.NoError(t, api.doPost(ctx, "Message/DeviceMetadata", ids, "2.0", &raw))
		check("POST Message/DeviceMetadata (query)", raw, []MessageDeviceMetadataV2{})
		t.Logf("device metadata: %s", raw)
	}

	// Members' user IDs are derived from their addresses, not only phones.
	for _, c := range convs.Conversations {
		members, err := api.GetConversationMembers(ctx, c.ConversationID)
		require.NoError(t, err)
		for _, m := range members {
			if m.Address != nil && m.UserIdentifier != nil {
				t.Logf("PhoneToHermesUserID(%q) == userIdentifier: %v", *m.Address,
					PhoneToHermesUserID(*m.Address) == *m.UserIdentifier)
			}
		}
	}

	if len(missing) > 0 {
		t.Errorf("fields not in the models:\n%s", fmt.Sprint(missing))
	}
}
