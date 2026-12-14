// Copyright ITsysCOM GmbH
// SPDX-License-Identifier: AGPL-3.0-or-later

package services

import (
	"context"
	"strings"
	"sync"

	"github.com/cgrates/birpc"
	"github.com/cgrates/cgrates/config"
	"github.com/cgrates/cgrates/engine"
	"github.com/cgrates/cgrates/servmanager"
	"github.com/cgrates/cgrates/utils"
	"github.com/cgrates/rpcclient"
)

// NewConnManagerService instantiates a new ConnManagerService.
func NewConnManagerService(cfg *config.CGRConfig) *ConnManagerService {
	return &ConnManagerService{
		cfg: cfg,
	}
}

// ConnManagerService implements Service interface.
type ConnManagerService struct {
	cfg     *config.CGRConfig
	connMgr *engine.ConnManager
	anz     *AnalyzerService
	agentV1 *agentV1 // AgentV1 service shared by all the agents
}

// Start handles the service start.
func (s *ConnManagerService) Start(shutdown *utils.SyncedChan, registry *servmanager.Registry) error {
	s.anz = registry.Lookup(utils.AnalyzerS).(*AnalyzerService)
	if s.anz.ShouldRun() { // wait for AnalyzerS only if it should run
		if _, err := registry.WaitForService(shutdown, utils.AnalyzerS, utils.StateServiceUP,
			s.cfg.GeneralCfg().ConnectTimeout); err != nil {
			return err
		}
	}
	cls, err := registry.WaitForService(shutdown, utils.CommonListenerS, utils.StateServiceUP,
		s.cfg.GeneralCfg().ConnectTimeout)
	if err != nil {
		return err
	}
	s.connMgr = engine.NewConnManager(s.cfg)
	s.agentV1 = &agentV1{agents: make(map[string][]*birpc.Service)}
	srv, err := birpc.NewService(s.agentV1, utils.AgentV1, true) // keeps its own Ping, answered by the agents
	if err != nil {
		return err
	}
	if err = cls.(*CommonListenerService).CLS().RpcRegister(srv); err != nil {
		return err
	}
	s.AddInternalConn(utils.Agents, srv)
	return nil
}

// Reload handles the config changes.
func (s *ConnManagerService) Reload(_ *utils.SyncedChan, _ *servmanager.Registry) error {
	s.connMgr.Reload()
	return nil
}

// Shutdown stops the service.
func (s *ConnManagerService) Shutdown(registry *servmanager.Registry) error {
	cl := registry.Lookup(utils.CommonListenerS).(*CommonListenerService).CLS()
	cl.RpcUnregisterName(utils.AgentV1)
	return nil
}

// ServiceName returns the service name
func (s *ConnManagerService) ServiceName() string {
	return utils.ConnManager
}

// ShouldRun returns if the service should be running.
func (s *ConnManagerService) ShouldRun() bool {
	return true
}

// ConnManager returns the ConnManager object.
func (s *ConnManagerService) ConnManager() *engine.ConnManager {
	return s.connMgr
}

// AddInternalConn registers direct internal RPC access for a service.
// TODO: Add function to remove internal conns (useful for shutdown).
func (s *ConnManagerService) AddInternalConn(svcName string, receiver birpc.ClientConnector) {
	route, exists := serviceMethods[svcName]
	if !exists {
		return
	}
	s.addInternalRoute(svcName, route, receiver)
}

func (s *ConnManagerService) addInternalRoute(svcName string, route internalRoute, conn birpc.ClientConnector) {
	ch := make(chan birpc.ClientConnector, 1)
	ch <- s.anz.GetInternalCodec(conn, svcName)
	s.connMgr.AddInternalConn(route.internalPath, route.receiver, ch)
	if route.biRPCPath != "" {
		s.connMgr.AddInternalConn(route.biRPCPath, route.receiver, ch)
	}
}

// AddAgents registers the agents of the service on the AgentV1 service shared by all the agents,
// replacing the agents registered before by the service. The AgentV1 methods of an agent are its
// V1 methods, without the V1 prefix.
func (s *ConnManagerService) AddAgents(svcName string, agnts ...any) error {
	srvs := make([]*birpc.Service, len(agnts)) // AgentV1 methods of the agents
	for i, agnt := range agnts {
		var err error
		if srvs[i], err = birpc.NewServiceWithMethodsRename(agnt, utils.AgentV1, true,
			func(oldFn string) (newFn string) {
				return strings.TrimPrefix(oldFn, "V1")
			}); err != nil {
			return err
		}
		if srvs[i].Methods[utils.Ping] == nil { // up once registered, like the other services
			srvs[i].Methods[utils.Ping] = pingM
		}
	}
	s.agentV1.mu.Lock()
	s.agentV1.agents[svcName] = srvs
	s.agentV1.mu.Unlock()
	return nil
}

// RemoveAgents removes the agents of the service from the AgentV1 service shared by all the agents
func (s *ConnManagerService) RemoveAgents(svcName string) {
	s.agentV1.mu.Lock()
	delete(s.agentV1.agents, svcName)
	s.agentV1.mu.Unlock()
}

// agentV1 is the AgentV1 service shared by all the agents, served over the listeners and on the
// *internal:*agents connections. Every call is sent to all the running agents, the agents not
// implementing the method answering NOT_IMPLEMENTED.
type agentV1 struct {
	mu     sync.RWMutex
	agents map[string][]*birpc.Service // [service name]AgentV1 methods of the agents of the service
}

// call sends the call to all the running agents. The call succeeds if at least one agent processed it,
// otherwise the error of the first agent implementing the method is returned, NOT_IMPLEMENTED if none does.
func (a *agentV1) call(ctx context.Context, method string, args any, reply *string) (err error) {
	a.mu.RLock()
	var srvs []*birpc.Service // agents to call
	for svcName := range a.agents {
		srvs = append(srvs, a.agents[svcName]...)
	}
	a.mu.RUnlock()
	methodName := strings.TrimPrefix(method, utils.AgentV1+utils.NestingSep) // name of the method within the agent services
	var processed bool                                                       // at least one agent processed the call
	for _, srv := range srvs {
		if srv.Methods[methodName] == nil { // agent not implementing the method
			continue
		}
		var rply string
		switch errAgnt := srv.Call(ctx, method, args, &rply); {
		case errAgnt == nil:
			processed = true
		case errAgnt.Error() == utils.ErrNotImplemented.Error():
		case err == nil:
			err = errAgnt
		}
	}
	if processed {
		*reply = utils.OK
		return nil
	}
	if err == nil {
		err = utils.ErrNotImplemented
	}
	return
}

// DisconnectSession asks the agents to disconnect the session
func (a *agentV1) DisconnectSession(ctx context.Context, args utils.CGREvent, reply *string) error {
	return a.call(ctx, utils.AgentV1DisconnectSession, args, reply)
}

// AlterSession asks the agents to alter the session
func (a *agentV1) AlterSession(ctx context.Context, args utils.CGREvent, reply *string) error {
	return a.call(ctx, utils.AgentV1AlterSession, args, reply)
}

// DisconnectPeer asks the agents to disconnect the peer
func (a *agentV1) DisconnectPeer(ctx context.Context, args *utils.DPRArgs, reply *string) error {
	return a.call(ctx, utils.AgentV1DisconnectPeer, args, reply)
}

// WarnDisconnect asks the agents to warn about the disconnect of the session
func (a *agentV1) WarnDisconnect(ctx context.Context, args map[string]any, reply *string) error {
	return a.call(ctx, utils.AgentV1WarnDisconnect, args, reply)
}

// PublishEvent sends the event to the agents
func (a *agentV1) PublishEvent(ctx context.Context, args *utils.CGREvent, reply *string) error {
	return a.call(ctx, utils.AgentV1PublishEvent, args, reply)
}

// Ping answers Pong when at least one of the running agents answers
func (a *agentV1) Ping(ctx context.Context, args *utils.CGREvent, reply *string) error {
	if err := a.call(ctx, utils.AgentV1Ping, args, reply); err != nil {
		return err
	}
	*reply = utils.Pong
	return nil
}

// internalRoute defines how a service's methods can be accessed internally within the system.
type internalRoute struct {
	receiver     string // method receiver name (e.g. "ChargerSv1")
	internalPath string // internal API path (e.g. *internal:*admins)
	biRPCPath    string // bidirectional API path, if supported (e.g. "*birpc_internal:sessions")
}

var serviceMethods = map[string]internalRoute{
	utils.AnalyzerS: {
		receiver:     utils.AnalyzerSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAnalyzerS),
	},
	utils.AdminS: {
		receiver:     utils.AdminSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAdminS),
	},
	utils.AttributeS: {
		receiver:     utils.AttributeSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAttributes),
	},
	utils.CacheS: {
		receiver:     utils.CacheSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaCaches),
	},
	utils.ChargerS: {
		receiver:     utils.ChargerSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaChargers),
	},
	utils.LoaderS: {
		receiver:     utils.LoaderSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaLoaders),
	},
	utils.ResourceS: {
		receiver:     utils.ResourceSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaResources),
	},
	utils.IPs: {
		receiver:     utils.IPsV1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaIPs),
	},
	utils.SessionS: {
		receiver:     utils.SessionSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaSessionS),
		biRPCPath:    utils.ConcatenatedKey(rpcclient.BiRPCInternal, utils.MetaSessionS),
	},
	utils.StatS: {
		receiver:     utils.StatSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaStats),
	},
	utils.RankingS: {
		receiver:     utils.RankingSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaRankings),
	},
	utils.TrendS: {
		receiver:     utils.TrendSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaTrends),
	},
	utils.RouteS: {
		receiver:     utils.RouteSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaRoutes),
	},
	utils.ThresholdS: {
		receiver:     utils.ThresholdSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaThresholds),
	},
	utils.ServiceManagerS: {
		receiver:     utils.ServiceManagerV1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaServiceManager),
	},
	utils.ConfigS: {
		receiver:     utils.ConfigSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaConfig),
	},
	utils.CoreS: {
		receiver:     utils.CoreSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaCores),
	},
	utils.EEs: {
		receiver:     utils.EeSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaEEs),
	},
	utils.RateS: {
		receiver:     utils.RateSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaRates),
	},
	utils.AccountS: {
		receiver:     utils.AccountSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAccounts),
	},
	utils.ActionS: {
		receiver:     utils.ActionSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaActions),
	},
	utils.TPeS: {
		receiver:     utils.TPeSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaTpes),
	},
	utils.EFs: {
		receiver:     utils.EfSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaEFs),
	},
	utils.ERs: {
		receiver:     utils.ErSv1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaERs),
	},
	utils.Agents: {
		receiver:     utils.AgentV1,
		internalPath: utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAgents),
	},
}
