package rabbitmq

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDialErrorHidesPassword(t *testing.T) {
	const password = "s3cr3t-pa55"
	for _, addr := range []string{
		"amqp://app:" + password + "@127.0.0.1:1/",
		"amqp://app:" + password + "@127.0.0.1:x/",
		"http://app:" + password + "@127.0.0.1:1/",
		"amqp://app:" + password + "%zz@127.0.0.1:1/",
	} {
		_, err := Dial(addr)
		if assert.Error(t, err, addr) {
			assert.NotContains(t, err.Error(), password, addr)
		}
	}
}
