// Copyright ITsysCOM GmbH
// SPDX-License-Identifier: AGPL-3.0-or-later

package services

import (
	"context"
	"errors"
	"testing"

	"github.com/cgrates/birpc"
	"github.com/cgrates/cgrates/commonlisteners"
	"github.com/cgrates/cgrates/config"
	"github.com/cgrates/cgrates/engine"
	"github.com/cgrates/cgrates/servmanager"
	"github.com/cgrates/cgrates/utils"
)

func TestNewRPCServiceAddsPing(t *testing.T) {
	srv, err := NewRPCService(new(rpcTestReceiver), "TestSv1")
	if err != nil {
		t.Fatal(err)
	}
	if _, has := srv.Methods[utils.Ping]; !has {
		t.Fatal("missing Ping")
	}
	var reply string
	if err := srv.Call(context.Background(), "TestSv1.Ping", &utils.CGREvent{}, &reply); err != nil {
		t.Fatal(err)
	}
	if reply != utils.Pong {
		t.Errorf("Ping reply = %q, want %q", reply, utils.Pong)
	}
}

func TestConfigServiceDuplicateRegistration(t *testing.T) {
	cfg := config.NewDefaultCGRConfig()
	cl := NewCommonListenerService(cfg)
	cl.cls = commonlisteners.NewCommonListenerS(nil)
	cm := NewConnManagerService(cfg)
	cm.connMgr = engine.NewConnManager(cfg)
	cm.anz = NewAnalyzerService(cfg)
	registry := servmanager.NewRegistry()
	registry.Register(cl, cm)
	for _, name := range []string{utils.CommonListenerS, utils.ConnManager} {
		if err := registry.SetState(name, utils.StateServiceUP); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewConfigService(cfg)
	shutdown := utils.NewSyncedChan()
	if err := svc.Start(shutdown, registry); err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(shutdown, registry); err == nil {
		t.Fatal("duplicate ConfigSv1 registration succeeded")
	}
}

type rpcTestReceiver struct{}

func (*rpcTestReceiver) Status(_ context.Context, _ *utils.CGREvent, reply *string) error {
	*reply = utils.OK
	return nil
}

// agent stubs registered on the shared AgentV1 service
type agentV1TestOK struct{ calls int }

func (a *agentV1TestOK) V1PublishEvent(_ context.Context, _ *utils.CGREvent, reply *string) error {
	a.calls++
	*reply = utils.OK
	return nil
}

type agentV1TestNotImpl struct{}

func (*agentV1TestNotImpl) V1PublishEvent(context.Context, *utils.CGREvent, *string) error {
	return utils.ErrNotImplemented
}

type agentV1TestErr struct{}

func (*agentV1TestErr) V1PublishEvent(context.Context, *utils.CGREvent, *string) error {
	return errors.New("publish failed")
}

// agent without V1PublishEvent
type agentV1TestNoMethod struct{}

func (*agentV1TestNoMethod) V1WarnDisconnect(context.Context, map[string]any, *string) error {
	return nil
}

func TestAgentV1PublishEvent(t *testing.T) {
	cfg := config.NewDefaultCGRConfig()
	cms := NewConnManagerService(cfg)
	cms.connMgr = engine.NewConnManager(cfg)
	cms.connMgr.SetCache(engine.NewCacheS(cfg, nil, nil, nil, engine.NewLocker(cfg)))
	cms.anz = NewAnalyzerService(cfg)
	cms.agentV1 = &agentV1{agents: make(map[string][]*birpc.Service)}
	srv, err := birpc.NewService(cms.agentV1, utils.AgentV1, true)
	if err != nil {
		t.Fatal(err)
	}
	cms.AddInternalConn(utils.Agents, srv)
	connID := utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAgents)
	publish := func() error {
		var reply string
		return cms.ConnManager().Call(t.Context(), []string{connID}, utils.AgentV1PublishEvent,
			&utils.CGREvent{Tenant: "cgrates.org", Event: map[string]any{utils.ID: "1001"},
				APIOpts: map[string]any{utils.MetaEventSource: utils.MetaActions}}, &reply)
	}

	if err := publish(); err == nil || err.Error() != utils.ErrNotImplemented.Error() {
		t.Errorf("no agents: expected %v, received %v", utils.ErrNotImplemented, err)
	}
	if err := cms.AddAgents("NoPublish", new(agentV1TestNotImpl), new(agentV1TestNoMethod)); err != nil {
		t.Fatal(err)
	}
	if err := publish(); err == nil || err.Error() != utils.ErrNotImplemented.Error() {
		t.Errorf("expected %v, received %v", utils.ErrNotImplemented, err)
	}
	// the error of an agent implementing the method is returned when no agent processed the event
	if err := cms.AddAgents("Failing", new(agentV1TestErr)); err != nil {
		t.Fatal(err)
	}
	if err := publish(); err == nil || err.Error() != "publish failed" {
		t.Errorf("expected publish failed, received %v", err)
	}
	okAgnt := new(agentV1TestOK)
	if err := cms.AddAgents("Publishing", okAgnt); err != nil {
		t.Fatal(err)
	}
	if err := publish(); err != nil || okAgnt.calls != 1 {
		t.Errorf("expected the event published once, received %d calls, err: %v", okAgnt.calls, err)
	}
	// adding the agents of a service again replaces them
	okAgnt2 := new(agentV1TestOK)
	if err := cms.AddAgents("Publishing", okAgnt2); err != nil {
		t.Fatal(err)
	}
	if err := publish(); err != nil || okAgnt.calls != 1 || okAgnt2.calls != 1 {
		t.Errorf("expected only the new agent called, received %d and %d calls, err: %v", okAgnt.calls, okAgnt2.calls, err)
	}
	for _, svcName := range []string{"Publishing", "Failing", "NoPublish"} {
		cms.RemoveAgents(svcName)
	}
	if err := publish(); err == nil || err.Error() != utils.ErrNotImplemented.Error() {
		t.Errorf("expected %v, received %v", utils.ErrNotImplemented, err)
	}
}

type agentV1TestPing struct{ ready bool }

func (a *agentV1TestPing) V1Ping(_ context.Context, _ *utils.CGREvent, reply *string) error {
	if !a.ready {
		return utils.NewErrNotConnected("TestAgent")
	}
	*reply = utils.Pong
	return nil
}

func TestAgentV1Ping(t *testing.T) {
	cfg := config.NewDefaultCGRConfig()
	cms := NewConnManagerService(cfg)
	cms.agentV1 = &agentV1{agents: make(map[string][]*birpc.Service)}
	srv, err := birpc.NewService(cms.agentV1, utils.AgentV1, true)
	if err != nil {
		t.Fatal(err)
	}
	ping := func() (string, error) {
		var reply string
		err := srv.Call(t.Context(), utils.AgentV1Ping, &utils.CGREvent{Tenant: "cgrates.org"}, &reply)
		return reply, err
	}

	if _, err := ping(); err == nil || err.Error() != utils.ErrNotImplemented.Error() {
		t.Errorf("no agents: expected %v, received %v", utils.ErrNotImplemented, err)
	}
	// an agent with its own Ping answers it
	agnt := new(agentV1TestPing)
	if err := cms.AddAgents("Pinging", agnt); err != nil {
		t.Fatal(err)
	}
	if _, err := ping(); err == nil || err.Error() != utils.NewErrNotConnected("TestAgent").Error() {
		t.Errorf("expected not connected, received %v", err)
	}
	agnt.ready = true
	if reply, err := ping(); err != nil || reply != utils.Pong {
		t.Errorf("expected %s, received %q, err: %v", utils.Pong, reply, err)
	}
	// an agent without its own Ping answers once registered
	cms.RemoveAgents("Pinging")
	if err := cms.AddAgents("NoPing", new(agentV1TestNoMethod)); err != nil {
		t.Fatal(err)
	}
	if reply, err := ping(); err != nil || reply != utils.Pong {
		t.Errorf("expected %s, received %q, err: %v", utils.Pong, reply, err)
	}
}
