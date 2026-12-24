package common

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewReplayableBodyReaderKeepsStorageLifecycleWithCaller(t *testing.T) {
	payload := []byte(`{"model":"test-model","input":"hello"}`)
	storage, err := CreateBodyStorage(payload)
	require.NoError(t, err)
	defer storage.Close()

	body := NewReplayableBodyReader(storage)
	assert.EqualValues(t, len(payload), body.Size())
	_, exposesCloser := any(body).(io.Closer)
	assert.False(t, exposesCloser, "the request body must not expose the storage closer")

	req, err := http.NewRequest(http.MethodPost, "https://example.com", body)
	require.NoError(t, err)
	require.NoError(t, req.Body.Close())

	replayBody, err := body.NewReader()
	require.NoError(t, err, "closing the HTTP request body must not close the storage")
	replay, err := io.ReadAll(replayBody)
	require.NoError(t, err)
	require.NoError(t, replayBody.Close())
	assert.Equal(t, payload, replay)

	require.NoError(t, storage.Close())
	_, err = body.NewReader()
	require.ErrorIs(t, err, ErrStorageClosed)
}

func TestBodyStorageStreamingSpillPreservesReplay(t *testing.T) {
	old := GetDiskCacheConfig()
	t.Cleanup(func() { SetDiskCacheConfig(old) })
	for _, tc := range []struct {
		name                      string
		length                    int64
		size                      int
		maxBytes                  int64
		capacity                  int
		disk, tooLarge, readError bool
	}{
		{"unknown_large", -1, 2 << 20, 3 << 20, 64, true, false, false},
		{"understated_large", 1, 2 << 20, 3 << 20, 64, true, false, false},
		{"known_large", 2 << 20, 2 << 20, 3 << 20, 64, true, false, false},
		{"threshold", -1, 1 << 20, 3 << 20, 64, true, false, false},
		{"small", -1, 31, 3 << 20, 64, false, false, false},
		{"empty", -1, 0, 3 << 20, 64, false, false, false},
		{"limit_exact", -1, 2 << 20, 2 << 20, 64, true, false, false},
		{"limit_exceeded", -1, (2 << 20) + 1, 2 << 20, 64, false, true, false},
		{"limit_below_threshold", -1, 32, 31, 64, false, true, false},
		{"disk_full_fallback", -1, 2 << 20, 3 << 20, 0, false, false, false},
		{"fallback_limit", -1, (2 << 20) + 1, 2 << 20, 0, false, true, false},
		{"read_failure_after_spill", -1, 2 << 20, 3 << 20, 64, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetDiskCacheConfig(DiskCacheConfig{Enabled: true, ThresholdMB: 1, MaxSizeMB: tc.capacity, Path: t.TempDir()})
			payload := []byte(strings.Repeat("x", tc.size))
			var reader io.Reader = bytes.NewReader(payload)
			readErr := errors.New("read interrupted")
			if tc.readError {
				reader = io.MultiReader(reader, iotest.ErrReader(readErr))
			}
			storage, err := CreateBodyStorageFromReader(reader, tc.length, tc.maxBytes)
			if tc.tooLarge || tc.readError {
				require.Nil(t, storage)
				if tc.tooLarge {
					require.ErrorIs(t, err, ErrRequestBodyTooLarge)
				} else {
					require.ErrorIs(t, err, readErr)
				}
			} else {
				require.NoError(t, err)
				t.Cleanup(func() { _ = storage.Close() })
				assert.Equal(t, tc.disk, storage.IsDisk())
				assert.EqualValues(t, len(payload), storage.Size())
				first, err := storage.NewReader()
				require.NoError(t, err)
				defer first.Close()
				second, err := storage.NewReader()
				require.NoError(t, err)
				defer second.Close()
				require.NoError(t, storage.Close())
				for _, replay := range []io.Reader{first, second} {
					got, err := io.ReadAll(replay)
					require.NoError(t, err)
					assert.Equal(t, payload, got)
				}
				_, err = storage.NewReader()
				require.ErrorIs(t, err, ErrStorageClosed)
			}
			entries, err := os.ReadDir(GetDiskCacheDir())
			if !os.IsNotExist(err) {
				require.NoError(t, err)
				assert.Empty(t, entries)
			}
		})
	}
}
