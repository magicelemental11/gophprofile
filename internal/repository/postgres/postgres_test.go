package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNewBadDSN(t *testing.T) {
	_, err := New(context.Background(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	assert.Error(t, err)
	_, err = New(context.Background(), "::bad::")
	assert.Error(t, err)
}

func TestNewErrorHidesPassword(t *testing.T) {
	const password = "s3cr3t-pa55"
	for _, dsn := range []string{
		"postgres://app:" + password + "@127.0.0.1:1/none?connect_timeout=1",
		"postgres://app:" + password + "@127.0.0.1:1/none?sslmode=bogus",
		"host=127.0.0.1 port=1 user=app password=" + password + " connect_timeout=1",
		"host=127.0.0.1 port=x user=app password=" + password,
		"host=127.0.0.1 port=x user=app password = " + password,
		"postgres://app:" + password + "@127.0.0.1:x/none",
		"postgres://app:" + password + "%zz@127.0.0.1:1/none",
	} {
		_, err := New(context.Background(), dsn)
		if assert.Error(t, err, dsn) {
			assert.NotContains(t, err.Error(), password, dsn)
		}
	}
}
