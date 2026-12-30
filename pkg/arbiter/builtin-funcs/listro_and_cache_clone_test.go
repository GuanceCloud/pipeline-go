package funcs

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShardedLRUClonesStoredKeys(t *testing.T) {
	bigBuf := strings.Repeat("x", 32<<10) + "^abc_[0-9]+$" + strings.Repeat("y", 32<<10)
	base := uintptr(unsafe.Pointer(unsafe.StringData(bigBuf)))
	size := uintptr(len(bigBuf))
	subKey := bigBuf[32<<10 : (32<<10)+12]

	c := newShardedLRU[int](64)
	_, err := c.GetOrLoad(subKey, func() (int, error) { return 42, nil })
	require.NoError(t, err)

	sh := c.shardFor(subKey)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for k := range sh.items {
		p := uintptr(unsafe.Pointer(unsafe.StringData(k)))
		assert.False(t, p >= base && p < base+size, "cached LRU key must be detached from large parent buffer")
	}
}
