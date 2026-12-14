package client

import (
	"errors"
	"sync"
	"time"
)

type Client struct {
	sendRequest    func(Request)
	extraGenerator ExtraGenerator
	responses      chan *Response
	done           chan struct{}
	listenerStore  listenerStore
	catchersStore  sync.Map
	confirmations  messageConfirmations
	catchTimeout   time.Duration
	proxies        []*AddProxyRequest

	// Configure with WithoutSendMessagePatch before starting the client.
	DisablePatch bool
}

type Option func(*Client)

func WithExtraGenerator(extraGenerator ExtraGenerator) Option {
	return func(client *Client) {
		client.extraGenerator = extraGenerator
	}
}

func WithCatchTimeout(timeout time.Duration) Option {
	return func(client *Client) {
		client.catchTimeout = timeout
	}
}

func WithProxy(req *AddProxyRequest) Option {
	return func(client *Client) {
		client.proxies = append(client.proxies, req)
	}
}

func WithoutSendMessagePatch() Option {
	return func(client *Client) {
		client.DisablePatch = true
	}
}

func SetLogLevel(level int32) {
	_, _ = SetLogVerbosityLevel(&SetLogVerbosityLevelRequest{
		NewVerbosityLevel: level,
	})
}

func SetFilePath(path string) {
	_, _ = SetLogStream(&SetLogStreamRequest{
		LogStream: &LogStreamFile{
			Path:           path,
			MaxFileSize:    10485760,
			RedirectStderr: true,
		},
	})
}

func newClient(send func(Request), options ...Option) *Client {
	client := &Client{
		sendRequest:    send,
		extraGenerator: UuidV4Generator(),
		catchTimeout:   60 * time.Second,
		responses:      make(chan *Response, 1000),
		done:           make(chan struct{}),
	}

	for _, option := range options {
		option(client)
	}

	return client
}

func NewClient(authorizationStateHandler AuthorizationStateHandler, options ...Option) (*Client, error) {
	transport := NewJsonClient()
	client := newClient(transport.Send, options...)

	tdlibInstance.addClient(transport.id, client)
	go client.receiver(transport.id)

	// Proxy requests need a running receiver, but must precede authorization.
	for _, proxy := range client.proxies {
		client.AddProxy(proxy)
	}
	client.proxies = nil

	if err := Authorize(client, authorizationStateHandler); err != nil {
		return nil, err
	}

	return client, nil
}

// processResponse reports whether TDLib has closed the client.
func (client *Client) processResponse(response *Response) bool {
	typ, err := UnmarshalType(response.Data)

	// A timeout can unregister a request while delivery is in progress.
	// Only one sender can claim the buffered channel, and nobody closes it.
	if response.Extra != "" {
		if value, ok := client.catchersStore.LoadAndDelete(response.Extra); ok {
			value.(chan *Response) <- response
		}
	}
	if err != nil {
		return false
	}

	if update, ok := typ.(*UpdateMessageSendSucceeded); ok && !client.DisablePatch && update.Message != nil {
		key := messageKey{update.Message.ChatId, update.OldMessageId}
		client.confirmations.confirm(key, update.Message.Id)
	}

	closed := false
	if update, ok := typ.(*UpdateAuthorizationState); ok {
		_, closed = update.AuthorizationState.(*AuthorizationStateClosed)
	}

	client.listenerStore.dispatch(typ)
	return closed
}

func (client *Client) receiver(id int) {
	defer tdlibInstance.removeClient(id)
	defer close(client.done)

	for response := range client.responses {
		if client.processResponse(response) {
			return
		}
	}
}

func (client *Client) Send(req Request) (*Response, error) {
	req.Extra = client.extraGenerator()
	catcher := make(chan *Response, 1)

	if _, loaded := client.catchersStore.LoadOrStore(req.Extra, catcher); loaded {
		return nil, errors.New("duplicate request extra")
	}
	defer client.catchersStore.CompareAndDelete(req.Extra, catcher)

	patch := !client.DisablePatch && req.Type == "sendMessage"
	if patch {
		client.confirmations.begin()
		defer client.confirmations.end()
	}

	client.sendRequest(req)

	select {
	case response := <-catcher:
		if patch && response.Type != "error" {
			return client.confirmations.patch(response)
		}
		return response, nil
	case <-time.After(client.catchTimeout):
		return nil, errors.New("response catching timeout")
	}
}

func (client *Client) GetListener() *Listener {
	listener := &Listener{RawUpdates: make(chan Type, 1000)}
	client.listenerStore.add(listener)

	return listener
}

func (client *Client) AddEventReceiver(msgType Type, channelCapacity int) *Listener {
	listener := &Listener{
		Updates: make(chan Type, channelCapacity),
		Filter:  msgType,
	}
	client.listenerStore.add(listener)

	return listener
}
