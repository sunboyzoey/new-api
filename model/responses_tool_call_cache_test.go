package model

import (
	"bytes"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesToolCallCacheIdentityAndConflicts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := ResponsesToolCallCacheKey{UserID: 8, TokenID: 9, Session: "session\x00thread", ChannelID: 131, CallID: "call_1"}
		raw := []byte(`{ "type":"function_call","call_id":"call_1","name":"probe","arguments":"{\"n\":9007199254740993}","namespace":"diagnostic" }`)
		original := bytes.Clone(raw)
		require.True(t, RememberResponsesToolCall(key, raw))
		raw[1] = '\t'
		got, ok := LookupResponsesToolCall(key)
		require.True(t, ok)
		require.Equal(t, original, got)
		got[0] = '['
		got, ok = LookupResponsesToolCall(key)
		require.True(t, ok)
		require.Equal(t, original, got)

		for _, wrong := range []ResponsesToolCallCacheKey{
			{7, 9, key.Session, 131, key.CallID}, {8, 7, key.Session, 131, key.CallID},
			{8, 9, "other\x00thread", 131, key.CallID}, {8, 9, "session\x00other", 131, key.CallID},
			{8, 9, key.Session, 143, key.CallID}, {8, 9, key.Session, 131, "call_2"},
		} {
			_, found := LookupResponsesToolCall(wrong)
			assert.False(t, found)
		}
		for _, invalid := range [][]byte{
			[]byte(`[{"type":"function_call"}]`),
			bytes.Replace(original, []byte("function_call"), []byte("function_call_output"), 1),
			bytes.Replace(original, []byte("call_1"), []byte("call_2"), 1),
			bytes.Replace(original, []byte(`"name":"probe"`), []byte(`"name":"probe","\u006eame":"other"`), 1),
			bytes.Repeat([]byte{' '}, maxResponsesToolCallBytes+1),
		} {
			assert.False(t, RememberResponsesToolCall(key, invalid))
		}
		require.True(t, RememberResponsesToolCall(key, original))

		changed := bytes.Replace(original, []byte("probe"), []byte("another_tool"), 1)
		var publishers sync.WaitGroup
		publishers.Go(func() { RememberResponsesToolCall(key, changed) })
		publishers.Go(func() { RememberResponsesToolCall(key, original) })
		publishers.Wait()
		_, ok = LookupResponsesToolCall(key)
		require.False(t, ok)
		require.False(t, RememberResponsesToolCall(key, original))
		time.Sleep(responsesToolCallTTL)
		synctest.Wait()
		require.True(t, RememberResponsesToolCall(key, changed))
		time.Sleep(responsesToolCallTTL)
		synctest.Wait()
	})
}

func TestResponsesToolCallCacheCapacityAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		key := ResponsesToolCallCacheKey{UserID: 1, TokenID: 1, Session: "capacity", ChannelID: 131, CallID: "id"}
		raw := []byte(`{"type":"function_call","call_id":"id","name":"sample","arguments":"{}"}`)
		for i := range maxResponsesToolCallEntries {
			key.Session = strconv.Itoa(i)
			require.True(t, RememberResponsesToolCall(key, raw))
		}
		key.Session = "full"
		require.False(t, RememberResponsesToolCall(key, raw))
		time.Sleep(responsesToolCallTTL - time.Second)
		key.Session = "0"
		require.True(t, RememberResponsesToolCall(key, raw))
		time.Sleep(time.Second)
		synctest.Wait()
		_, ok := LookupResponsesToolCall(key)
		require.False(t, ok)
		key.Session = "full"
		require.True(t, RememberResponsesToolCall(key, raw))
		time.Sleep(responsesToolCallTTL)
		synctest.Wait()
	})
}
