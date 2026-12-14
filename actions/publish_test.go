// Copyright ITsysCOM GmbH
// SPDX-License-Identifier: AGPL-3.0-or-later

package actions

import (
	"context"
	"reflect"
	"testing"

	"github.com/cgrates/birpc"
	"github.com/cgrates/cgrates/config"
	"github.com/cgrates/cgrates/engine"
	"github.com/cgrates/cgrates/utils"
)

func TestACPublishExecute(t *testing.T) {
	cfg := config.NewDefaultCGRConfig()
	cfg.ActionSCfg().Conns = map[string][]*config.DynamicConns{
		utils.MetaAgents: {{ConnIDs: []string{utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAgents)}}},
	}
	var rcvEv *utils.CGREvent // event received by the agent
	internalChan := make(chan birpc.ClientConnector, 1)
	internalChan <- &ccMock{calls: map[string]func(_ context.Context, args, reply any) error{
		utils.AgentV1PublishEvent: func(_ context.Context, args, reply any) error {
			rcvEv = args.(*utils.CGREvent)
			*reply.(*string) = utils.OK
			return nil
		},
	}}
	connMngr := engine.NewConnManager(cfg)
	connMngr.SetCache(engine.NewCacheS(cfg, nil, nil, nil, engine.NewLocker(cfg)))
	connMngr.AddInternalConn(utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAgents),
		utils.AgentV1, internalChan)

	aCfg := &utils.APAction{ID: "PUBLISH", Type: utils.MetaPublishEvent}
	act, err := newActioner(context.Background(), nil, cfg, nil, engine.NewFilterS(cfg, nil, nil),
		nil, connMngr, aCfg, "cgrates.org")
	if err != nil {
		t.Fatal(err)
	}
	if act.id() != "PUBLISH" || act.cfg() != aCfg {
		t.Errorf("unexpected actioner: %+v", act)
	}
	ev := map[string]any{utils.ID: "1001", utils.Balances: map[string]any{}}
	if err := act.execute(context.Background(), utils.MapStorage{
		utils.MetaReq:  ev,
		utils.MetaOpts: map[string]any{utils.MetaEventType: utils.MetaAccount},
	}, utils.EmptyString); err != nil {
		t.Fatal(err)
	}
	if rcvEv == nil || rcvEv.Tenant != "cgrates.org" || !reflect.DeepEqual(rcvEv.Event, ev) ||
		rcvEv.APIOpts[utils.MetaEventSource] != utils.MetaActions ||
		rcvEv.APIOpts[utils.MetaEventType] != utils.MetaAccount {
		t.Errorf("unexpected event: %s", utils.ToJSON(rcvEv))
	}

	// missing event
	if err := act.execute(context.Background(), utils.MapStorage{}, utils.EmptyString); err == nil {
		t.Error("expected error")
	}
	// no connections
	cfg.ActionSCfg().Conns = nil
	if err := act.execute(context.Background(), utils.MapStorage{utils.MetaReq: ev},
		utils.EmptyString); err == nil || err.Error() != utils.NewErrMandatoryIeMissing("connIDs").Error() {
		t.Errorf("expected missing connections error, received: %v", err)
	}
}
