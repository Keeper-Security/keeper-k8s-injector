package ksm

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLookupErrors_KeepMessageAndClassify(t *testing.T) {
	nf := notFoundf("no record found with title: %s", "db")
	amb := ambiguousf("multiple records (%d) found with title: %s (strict mode enabled)", 2, "db")

	assert.Equal(t, "no record found with title: db", nf.Error(), "message must not change: users and logs rely on it")
	assert.True(t, errors.Is(nf, ErrRecordNotFound))
	assert.True(t, errors.Is(amb, ErrAmbiguousRecord))
	assert.True(t, IsLookupError(fmt.Errorf("fetch: %w", nf)), "classification survives wrapping")
	assert.False(t, IsLookupError(errors.New("dial tcp: connection refused")))
}
