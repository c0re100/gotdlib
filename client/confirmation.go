package client

import (
	"encoding/json"
	"strconv"
	"sync"
	"time"
)

const (
	confirmationTimeout   = time.Second
	maxEarlyConfirmations = 1000
)

type messageKey struct {
	chatID int64
	oldID  int64
}

type earlyConfirmation struct {
	id      int64
	expires time.Time
}

// A send can be confirmed before its caller reads the initial response.
// Match both arrival orders under one lock, without retaining whole messages.
type messageConfirmations struct {
	mu      sync.Mutex
	active  int
	waiting map[messageKey]chan int64
	early   map[messageKey]earlyConfirmation
}

func (c *messageConfirmations) begin() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.active++
}

func (c *messageConfirmations) end() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.active--
	if c.active == 0 {
		clear(c.early)
	}
}

func (c *messageConfirmations) confirm(key messageKey, id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if waiter := c.waiting[key]; waiter != nil {
		delete(c.waiting, key)
		waiter <- id
		return
	}

	if c.active == 0 {
		return
	}

	now := time.Now()
	if c.early == nil {
		c.early = make(map[messageKey]earlyConfirmation)
	}
	if len(c.early) >= maxEarlyConfirmations {
		for k, entry := range c.early {
			if !now.Before(entry.expires) {
				delete(c.early, k)
			}
		}
	}
	if len(c.early) < maxEarlyConfirmations {
		c.early[key] = earlyConfirmation{id, now.Add(confirmationTimeout)}
	}
}

func (c *messageConfirmations) wait(key messageKey) (int64, bool) {
	c.mu.Lock()
	if entry, ok := c.early[key]; ok {
		delete(c.early, key)
		if time.Now().Before(entry.expires) {
			c.mu.Unlock()
			return entry.id, true
		}
	}

	if c.waiting == nil {
		c.waiting = make(map[messageKey]chan int64)
	}
	waiter := make(chan int64, 1)
	c.waiting[key] = waiter
	c.mu.Unlock()

	select {
	case id := <-waiter:
		return id, true
	case <-time.After(confirmationTimeout):
		c.mu.Lock()
		defer c.mu.Unlock()

		if c.waiting[key] == waiter {
			delete(c.waiting, key)
		}

		// If both cases became ready, prefer a confirmation already delivered.
		select {
		case id := <-waiter:
			return id, true
		default:
			return 0, false
		}
	}
}

func (c *messageConfirmations) patch(response *Response) (*Response, error) {
	message, err := UnmarshalMessage(response.Data)
	if err != nil {
		return nil, err
	}
	switch message.Content.(type) {
	case *MessageText, *MessageDice:
	default:
		return response, nil
	}

	id, ok := c.wait(messageKey{message.ChatId, message.Id})
	if !ok {
		return response, nil
	}

	// Only replace the top-level ID. Preserve @extra and any unknown fields
	// while removing the pending state from the confirmed message.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(response.Data, &fields); err != nil {
		return nil, err
	}
	fields["id"] = json.RawMessage(strconv.FormatInt(id, 10))
	delete(fields, "sending_state")

	patched := *response
	patched.Data, err = json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return &patched, nil
}
