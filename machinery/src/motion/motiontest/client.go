// Package motiontest provides an in-memory MQTT client for motion tests.
package motiontest

import (
	"sync"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Published is one message handed to Client.Publish.
type Published struct {
	Topic   string
	QoS     byte
	Payload interface{}
}

// Client records published messages. Methods other than Publish are not
// implemented and panic when called.
type Client struct {
	mqtt.Client
	mu       sync.Mutex
	messages []Published
}

// Publish records the message.
func (c *Client) Publish(topic string, qos byte, retained bool, payload interface{}) mqtt.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages = append(c.messages, Published{Topic: topic, QoS: qos, Payload: payload})
	return &mqtt.DummyToken{}
}

// Messages returns a copy of the published messages.
func (c *Client) Messages() []Published {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Published(nil), c.messages...)
}
