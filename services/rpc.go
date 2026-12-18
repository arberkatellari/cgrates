// Copyright ITsysCOM GmbH
// SPDX-License-Identifier: AGPL-3.0-or-later

package services

import (
	"context"
	"reflect"
	"strings"

	"github.com/cgrates/birpc"
	"github.com/cgrates/cgrates/commonlisteners"
	"github.com/cgrates/cgrates/utils"
)

// NewRPCService builds a named RPC service with the standard CGRateS Ping method. The AgentV1 methods
// of an agent are its V1 methods without the V1 prefix.
func NewRPCService(rcvr any, name string) (*birpc.Service, error) {
	if name == utils.AgentV1 {
		return birpc.NewServiceWithMethodsRename(rcvr, name, true,
			func(oldFn string) (newFn string) {
				return strings.TrimPrefix(oldFn, utils.V1Prfx)
			})
	}
	srv, err := birpc.NewService(rcvr, name, true)
	if err != nil {
		return nil, err
	}
	srv.Methods[utils.Ping] = pingM
	return srv, nil
}

// RegisterRPCService builds a named RPC service with Ping and registers it on cl. An agent is not
// registered on cl, which serves the AgentV1 service shared by all the agents (see AddInternalConn).
func RegisterRPCService(cl *commonlisteners.CommonListenerS, rcvr any, name string) (*birpc.Service, error) {
	srv, err := NewRPCService(rcvr, name)
	if err != nil {
		return nil, err
	}
	if name == utils.AgentV1 {
		return srv, nil
	}
	if err := cl.RpcRegister(srv); err != nil {
		return nil, err
	}
	return srv, nil
}

func ping(_ any, _ context.Context, _ *utils.CGREvent, reply *string) error {
	*reply = utils.Pong
	return nil
}

var pingM = &birpc.MethodType{
	Method: reflect.Method{
		Name: utils.Ping,
		Type: reflect.TypeOf(ping),
		Func: reflect.ValueOf(ping),
	},
	ArgType:   reflect.TypeFor[*utils.CGREvent](),
	ReplyType: reflect.TypeFor[*string](),
}
