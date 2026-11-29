package client

import "github.com/nexw/portweave/protocol"

type envelope = protocol.Envelope
type hello = protocol.Hello
type config = protocol.Config
type muxConfig = protocol.Mux
type welcome = protocol.Welcome

var send = protocol.Send
var receive = protocol.Receive
