// Copyright ITsysCOM GmbH
// SPDX-License-Identifier: AGPL-3.0-or-later

package agents

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cgrates/birpc"
	"github.com/cgrates/cgrates/config"
	"github.com/cgrates/cgrates/engine"
	"github.com/cgrates/cgrates/sessions"
	"github.com/cgrates/cgrates/thresholds"
	"github.com/cgrates/cgrates/utils"
	"github.com/cgrates/go-diameter/diam"
	"github.com/cgrates/go-diameter/diam/avp"
	"github.com/cgrates/go-diameter/diam/datatype"
	"github.com/cgrates/go-diameter/diam/dict"
	"github.com/cgrates/go-diameter/diam/sm"
	"github.com/cgrates/rpcclient"
)

func TestDAsSessionSClientIface(t *testing.T) {
	_ = sessions.BiRPCClient(new(DiameterAgent))
}

type testMockSessionConn struct {
	calls map[string]func(_ context.Context, _, _ any) error
}

func (s *testMockSessionConn) Call(ctx context.Context, method string, arg, rply any) error {
	if call, has := s.calls[method]; has {
		return call(ctx, arg, rply)
	}
	return rpcclient.ErrUnsupporteServiceMethod
}

func (s *testMockSessionConn) RegisterInternalBiJSONConn(ctx context.Context, arg string, reply *string) error {
	return s.Call(ctx, utils.SessionSv1RegisterInternalBiJSONConn, arg, reply)
}

func (s *testMockSessionConn) ProcessEvent(ctx context.Context, arg *utils.CGREvent, reply *sessions.V1ProcessEventReply) error {
	return s.Call(ctx, utils.SessionSv1ProcessEvent, arg, reply)
}

func (s *testMockSessionConn) Handlers() (b map[string]any) {
	b = make(map[string]any)
	for n, f := range s.calls {
		b[n] = f
	}
	return
}

func TestProcessRequest(t *testing.T) {
	cfg := config.NewDefaultCGRConfig()
	locker := engine.NewLocker(cfg)
	data, _ := engine.NewInternalDB(nil, cfg.DbCfg().Items)
	dbCM := engine.NewDBConnManager(map[string]engine.DataDB{utils.MetaDefault: data}, cfg.DbCfg())
	dm := engine.NewDataManager(dbCM, cfg, nil, locker)
	cacheS := engine.NewCacheS(cfg, nil, nil, nil, locker)
	dm.SetCache(cacheS)
	filters := engine.NewFilterS(cfg, nil, dm) // no need for filterS but still try to configure the dm :D

	cgrRplyNM := &utils.DataNode{Type: utils.NMMapType, Map: map[string]*utils.DataNode{}}
	rply := utils.NewOrderedNavigableMap()
	diamDP := utils.MapStorage{
		"SessionId":   "123456",
		"Account":     "1001",
		"Destination": "1003",
		"Usage":       10 * time.Second,
	}
	reqProcessor := &config.RequestProcessor{
		ID:      "Default",
		Tenant:  utils.NewRSRParsersMustCompile("cgrates.org", utils.InfieldSep),
		Filters: []string{},
		RequestFields: []*config.FCTemplate{
			{Tag: utils.ToR,
				Type: utils.MetaConstant, Path: utils.MetaCgreq + utils.NestingSep + utils.ToR,
				Value: utils.NewRSRParsersMustCompile(utils.MetaVoice, utils.InfieldSep)},
			{Tag: utils.OriginID,
				Type: utils.MetaComposed, Path: utils.MetaCgreq + utils.NestingSep + utils.OriginID,
				Value: utils.NewRSRParsersMustCompile("~*req.SessionId", utils.InfieldSep), Mandatory: true},
			{Tag: utils.OriginHost,
				Type: utils.MetaVariable, Path: utils.MetaCgreq + utils.NestingSep + utils.OriginHost,
				Value: utils.NewRSRParsersMustCompile("~*vars.*remoteAddress", utils.InfieldSep), Mandatory: true},
			{Tag: utils.Category,
				Type: utils.MetaConstant, Path: utils.MetaCgreq + utils.NestingSep + utils.Category,
				Value: utils.NewRSRParsersMustCompile(utils.Call, utils.InfieldSep)},
			{Tag: utils.AccountField,
				Type: utils.MetaComposed, Path: utils.MetaCgreq + utils.NestingSep + utils.AccountField,
				Value: utils.NewRSRParsersMustCompile("~*req.Account", utils.InfieldSep), Mandatory: true},
			{Tag: utils.Destination,
				Type: utils.MetaComposed, Path: utils.MetaCgreq + utils.NestingSep + utils.Destination,
				Value: utils.NewRSRParsersMustCompile("~*req.Destination", utils.InfieldSep), Mandatory: true},
			{Tag: utils.Usage,
				Type: utils.MetaComposed, Path: utils.MetaCgreq + utils.NestingSep + utils.Usage,
				Value: utils.NewRSRParsersMustCompile("~*req.Usage", utils.InfieldSep), Mandatory: true},
		},
		ReplyFields: []*config.FCTemplate{
			{Tag: "ResultCode",
				Type: utils.MetaConstant, Path: utils.MetaRep + utils.NestingSep + "ResultCode",
				Value: utils.NewRSRParsersMustCompile("2001", utils.InfieldSep)},
			{Tag: "GrantedUnits",
				Type: utils.MetaVariable, Path: utils.MetaRep + utils.NestingSep + "Granted-Service-Unit.CC-Time",
				Value:     utils.NewRSRParsersMustCompile("~*cgrep.AccountsUsage.*primary{*durationSeconds}", utils.InfieldSep),
				Mandatory: true},
		},
	}
	for _, v := range reqProcessor.RequestFields {
		v.ComputePath()
	}
	for _, v := range reqProcessor.ReplyFields {
		v.ComputePath()
	}
	reqVars := &utils.DataNode{Type: utils.NMMapType, Map: map[string]*utils.DataNode{
		utils.OriginHost:        utils.NewLeafNode(cfg.DiameterAgentCfg().OriginHost),
		utils.OriginRealm:       utils.NewLeafNode(cfg.DiameterAgentCfg().OriginRealm),
		utils.ProductName:       utils.NewLeafNode(cfg.DiameterAgentCfg().ProductName),
		utils.MetaApp:           utils.NewLeafNode("appName"),
		utils.MetaAppID:         utils.NewLeafNode("appID"),
		utils.MetaCmd:           utils.NewLeafNode("cmdR"),
		utils.MetaRemoteAddress: utils.NewLeafNode(utils.LocalAddr().String()),
	}}

	expAPIOpts := map[string]any{
		utils.MetaEventSource: utils.DiameterAgent,
	}
	var callback *birpc.Service
	registered := false
	sS := &testMockSessionConn{calls: map[string]func(_ context.Context, _, _ any) error{
		utils.SessionSv1RegisterInternalBiJSONConn: func(ctx context.Context, arg, _ any) error {
			if got := birpc.ClientFromContext(ctx); got != callback {
				t.Errorf("expected callback %p, got %v", callback, got)
			}
			if want := utils.ConcatenatedKey(rpcclient.BiRPCInternal, utils.MetaSessionS); arg != want {
				t.Errorf("expected connection ID %q, got %v", want, arg)
			}
			registered = true
			return nil
		},
		utils.SessionSv1ProcessEvent: func(ctx context.Context, arg, rply any) error {
			if got := birpc.ClientFromContext(ctx); got != callback {
				t.Errorf("expected callback %p, got %v", callback, got)
			}
			var id string
			if arg == nil {
				t.Errorf("args is nil")
			} else if rargs, can := arg.(*utils.CGREvent); !can {
				t.Errorf("args is not of utils.CGREvent type")
			} else {
				id = rargs.ID
			}
			expargs := &utils.CGREvent{
				Tenant: "cgrates.org",
				ID:     id,
				Event: map[string]any{
					"Account":     "1001",
					"Category":    "call",
					"Destination": "1003",
					"OriginHost":  "local",
					"OriginID":    "123456",
					"ToR":         "*voice",
					"Usage":       "10s",
				},
				APIOpts: expAPIOpts,
			}
			if !reflect.DeepEqual(expargs, arg) {
				t.Errorf("Expected:%s ,received: %s", utils.ToJSON(expargs), utils.ToJSON(arg))
			}
			prply, can := rply.(*sessions.V1ProcessEventReply)
			if !can {
				t.Errorf("Wrong argument type : %T", rply)
				return nil
			}
			*prply = sessions.V1ProcessEventReply{
				AccountsUsage: map[string]time.Duration{utils.MetaPrimary: 10 * time.Second},
			}
			return nil
		},
	}}
	reqProcessor.Flags = utils.FlagsWithParamsFromSlice([]string{utils.MetaSessionS})
	agReq := NewAgentRequest(diamDP, reqVars, cgrRplyNM, rply, nil,
		reqProcessor.Tenant, cfg.GeneralCfg().DefaultTenant,
		cfg.GeneralCfg().DefaultTimezone, cfg, cacheS, filters, nil)

	sessionService, err := birpc.NewService(sS, utils.SessionSv1, true)
	if err != nil {
		t.Fatal(err)
	}
	internalSessionSChan := make(chan birpc.ClientConnector, 1)
	internalSessionSChan <- sessionService
	connMgr := engine.NewConnManager(cfg)
	connMgr.SetCache(cacheS)
	connMgr.AddInternalConn(utils.ConcatenatedKey(utils.MetaInternal, utils.MetaSessionS), utils.SessionSv1, internalSessionSChan)
	connMgr.AddInternalConn(utils.ConcatenatedKey(rpcclient.BiRPCInternal, utils.MetaSessionS), utils.SessionSv1, internalSessionSChan)
	da := &DiameterAgent{
		cgrCfg:  cfg,
		fltrS:   filters,
		connMgr: connMgr,
	}
	callback, err = birpc.NewService(da, "", false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(birpc.WithClient(context.Background(), callback), time.Minute)
	defer cancel()
	da.ctx = ctx
	tmpls := []*config.FCTemplate{
		{Tag: "ResultCode",
			Type: utils.MetaConstant, Path: utils.MetaRep + utils.NestingSep + "ResultCode",
			Value: utils.NewRSRParsersMustCompile("2001", utils.InfieldSep)},
		{Tag: "GrantedUnits",
			Type: utils.MetaVariable, Path: utils.MetaRep + utils.NestingSep + "Granted-Service-Unit.CC-Time",
			Value:     utils.NewRSRParsersMustCompile("~*cgrep.AccountsUsage.*primary{*durationSeconds}", utils.InfieldSep),
			Mandatory: true},
	}
	for _, v := range tmpls {
		v.ComputePath()
	}
	clnReq := reqProcessor.Clone()
	clnReq.ReplyFields = tmpls
	pr, err := processRequest(da.ctx, clnReq, agReq, utils.DiameterAgent, connMgr, []string{"*internal"}, nil, nil, da.fltrS)
	if err != nil {
		t.Error(err)
	} else if !pr {
		t.Errorf("Expected the request to be processed")
	} else if len(rply.GetOrder()) != 2 {
		t.Errorf("Expected the reply to have 2 values received: %s", rply.String())
	}

	reqProcessor.Flags = utils.FlagsWithParamsFromSlice([]string{utils.MetaSessionS})

	tmpls2 := []*config.FCTemplate{
		{Type: utils.MetaConstant, Path: utils.MetaOpts + utils.NestingSep + utils.MetaSession,
			Value: utils.NewRSRParsersMustCompile("true", utils.InfieldSep)},
		{Type: utils.MetaConstant, Path: utils.MetaOpts + utils.NestingSep + utils.MetaAttributes,
			Value: utils.NewRSRParsersMustCompile("true", utils.InfieldSep)},
	}
	for _, v := range tmpls2 {
		v.ComputePath()
	}
	clnReq2 := reqProcessor.Clone()
	clnReq2.RequestFields = append(clnReq2.RequestFields, tmpls2...)
	cgrRplyNM = &utils.DataNode{Type: utils.NMMapType, Map: map[string]*utils.DataNode{}}
	rply = utils.NewOrderedNavigableMap()

	agReq = NewAgentRequest(diamDP, reqVars, cgrRplyNM, rply, nil,
		reqProcessor.Tenant, cfg.GeneralCfg().DefaultTenant,
		cfg.GeneralCfg().DefaultTimezone, cfg, cacheS, filters, nil)

	expAPIOpts = map[string]any{
		utils.MetaAttributes:  "true",
		utils.MetaSession:     "true",
		utils.MetaEventSource: utils.DiameterAgent,
	}
	pr, err = processRequest(da.ctx, clnReq2, agReq, utils.DiameterAgent, connMgr,
		[]string{utils.ConcatenatedKey(rpcclient.BiRPCInternal, utils.MetaSessionS)}, nil, nil, da.fltrS)
	if err != nil {
		t.Error(err)
	} else if !pr {
		t.Errorf("Expected the request to be processed")
	} else if len(rply.GetOrder()) != 2 {
		t.Errorf("Expected the reply to have 2 values received: %s", rply.String())
	}

	if !registered {
		t.Error("internal callback connection was not registered")
	}
	reqProcessor.Flags = utils.FlagsWithParamsFromSlice([]string{utils.MetaSessionS})

	tmpls = []*config.FCTemplate{
		{Type: utils.MetaConstant, Path: utils.MetaOpts + utils.NestingSep + utils.MetaSession,
			Value: utils.NewRSRParsersMustCompile("true", utils.InfieldSep)},
		{Type: utils.MetaConstant, Path: utils.MetaOpts + utils.NestingSep + utils.MetaAttributes,
			Value: utils.NewRSRParsersMustCompile("true", utils.InfieldSep)},
	}
	for _, v := range tmpls {
		v.ComputePath()
	}
	clnReq = reqProcessor.Clone()
	clnReq.RequestFields = append(clnReq.RequestFields, tmpls...)
	cgrRplyNM = &utils.DataNode{Type: utils.NMMapType, Map: map[string]*utils.DataNode{}}
	rply = utils.NewOrderedNavigableMap()

	agReq = NewAgentRequest(diamDP, reqVars, cgrRplyNM, rply, nil,
		reqProcessor.Tenant, cfg.GeneralCfg().DefaultTenant,
		cfg.GeneralCfg().DefaultTimezone, cfg, cacheS, filters, nil)

	expAPIOpts = map[string]any{
		utils.MetaAttributes:  "true",
		utils.MetaSession:     "true",
		utils.MetaEventSource: utils.DiameterAgent,
	}
	pr, err = processRequest(da.ctx, clnReq, agReq, utils.DiameterAgent, connMgr, []string{"*internal"}, nil, nil, da.fltrS)
	if err != nil {
		t.Error(err)
	} else if !pr {
		t.Errorf("Expected the request to be processed")
	} else if len(rply.GetOrder()) != 2 {
		t.Errorf("Expected the reply to have 2 values received: %s", rply.String())
	}
	reqProcessor.Flags = utils.FlagsWithParamsFromSlice([]string{utils.MetaSessionS})
	tmpls = []*config.FCTemplate{
		{Type: utils.MetaConstant, Path: utils.MetaOpts + utils.NestingSep + utils.MetaTerminate,
			Value: utils.NewRSRParsersMustCompile("true", utils.InfieldSep)},
	}
	for _, v := range tmpls {
		v.ComputePath()
	}
	reqProcessor.ReplyFields = []*config.FCTemplate{{Tag: "ResultCode",
		Type: utils.MetaConstant, Path: utils.MetaRep + utils.NestingSep + "ResultCode",
		Value: utils.NewRSRParsersMustCompile("2001", utils.InfieldSep)}}
	for _, v := range reqProcessor.ReplyFields {
		v.ComputePath()
	}
	clnReq = reqProcessor.Clone()
	clnReq.RequestFields = append(clnReq.RequestFields, tmpls...)
	cgrRplyNM = &utils.DataNode{Type: utils.NMMapType, Map: map[string]*utils.DataNode{}}
	rply = utils.NewOrderedNavigableMap()

	agReq = NewAgentRequest(diamDP, reqVars, cgrRplyNM, rply, nil,
		reqProcessor.Tenant, cfg.GeneralCfg().DefaultTenant,
		cfg.GeneralCfg().DefaultTimezone, cfg, cacheS, filters, nil)

	expAPIOpts = map[string]any{
		utils.MetaTerminate:   "true",
		utils.MetaEventSource: utils.DiameterAgent,
	}
	pr, err = processRequest(da.ctx, clnReq, agReq, utils.DiameterAgent, connMgr, []string{"*internal"}, nil, nil, da.fltrS)
	if err != nil {
		t.Error(err)
	} else if !pr {
		t.Errorf("Expected the request to be processed")
	} else if len(rply.GetOrder()) != 1 {
		t.Errorf("Expected the reply to have one value received: %s", rply.String())
	}

	reqProcessor.Flags = utils.FlagsWithParamsFromSlice([]string{utils.MetaSessionS})
	tmpls = []*config.FCTemplate{
		{Type: utils.MetaConstant, Path: utils.MetaOpts + utils.NestingSep + utils.MetaSession,
			Value: utils.NewRSRParsersMustCompile("true", utils.InfieldSep)},
		{Type: utils.MetaConstant, Path: utils.MetaOpts + utils.NestingSep + utils.MetaTerminate,
			Value: utils.NewRSRParsersMustCompile("true", utils.InfieldSep)},
		{Type: utils.MetaConstant, Path: utils.MetaOpts + utils.NestingSep + utils.MetaAttributes,
			Value: utils.NewRSRParsersMustCompile("true", utils.InfieldSep)},
	}
	for _, v := range tmpls {
		v.ComputePath()
	}
	clnReq = reqProcessor.Clone()
	clnReq.RequestFields = append(clnReq.RequestFields, tmpls...)
	cgrRplyNM = &utils.DataNode{Type: utils.NMMapType, Map: map[string]*utils.DataNode{}}
	rply = utils.NewOrderedNavigableMap()

	agReq = NewAgentRequest(diamDP, reqVars, cgrRplyNM, rply, nil,
		reqProcessor.Tenant, cfg.GeneralCfg().DefaultTenant,
		cfg.GeneralCfg().DefaultTimezone, cfg, cacheS, filters, nil)

	expAPIOpts = map[string]any{
		utils.MetaSession:     "true",
		utils.MetaTerminate:   "true",
		utils.MetaAttributes:  "true",
		utils.MetaEventSource: utils.DiameterAgent,
	}
	pr, err = processRequest(da.ctx, clnReq, agReq, utils.DiameterAgent, connMgr, []string{"*internal"}, nil, nil, da.fltrS)
	if err != nil {
		t.Error(err)
	} else if !pr {
		t.Errorf("Expected the request to be processed")
	} else if len(rply.GetOrder()) != 1 {
		t.Errorf("Expected the reply to have one value received: %s", rply.String())
	}
}

type capturingConn struct {
	diam.Conn
	written [][]byte
}

func (c *capturingConn) Write(b []byte) (int, error) {
	c.written = append(c.written, append([]byte(nil), b...))
	return len(b), nil
}

func (c *capturingConn) WriteStream(b []byte, _ uint) (int, error) { return c.Write(b) }

// Test to check the flags of RAR where REQ and PXY flags are present
func TestServerInitiatedRequestsAreProxiable(t *testing.T) {
	cfg := config.NewDefaultCGRConfig()
	conn := &capturingConn{}

	// The cached CCR the agent builds the RAR from.
	ccr := diam.NewRequest(diam.CreditControl, 4, nil)
	ccr.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String("sess1"))
	ccr.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity("pgw.example.org"))
	ccr.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity("example.org"))

	locker := engine.NewLocker(cfg)
	da := &DiameterAgent{
		cgrCfg: cfg,
		cache:  engine.NewCacheS(cfg, nil, nil, nil, locker),
		raa:    make(map[string]chan *diam.Message),
	}
	da.cache.Set(context.TODO(), utils.CacheDiameterMessages, "sess1",
		&diamMsgData{c: conn, m: ccr, vars: &utils.DataNode{Type: utils.NMMapType, Map: map[string]*utils.DataNode{}}}, nil, true, utils.NonTransactional)
	defer da.cache.Remove(context.TODO(), utils.CacheDiameterMessages, "sess1",
		true, utils.NonTransactional)
	cgrEv := utils.CGREvent{Event: map[string]any{utils.OriginID: "sess1"}}
	var reply string
	if err := da.V1AlterSession(nil, cgrEv, &reply); err != utils.ErrTimedOut {
		t.Fatalf("expected ErrTimedOut waiting for the RAA, got: %v", err)
	}

	if len(conn.written) != 1 {
		t.Fatalf("expected exactly one request on the wire, got %d", len(conn.written))
	}

	var hdr diam.Header
	if err := hdr.DecodeFromBytes(conn.written[0]); err != nil {
		t.Fatalf("could not decode the request we wrote: %v", err)
	}
	if hdr.CommandCode != diam.ReAuth {
		t.Errorf("expected a RAR (258), got command code %d", hdr.CommandCode)
	}
	if hdr.CommandFlags&diam.RequestFlag == 0 {
		t.Error("the R bit is not set; this is not a request")
	}
	if hdr.CommandFlags&diam.ProxiableFlag == 0 {
		t.Error("the P bit is not set: a relay agent answers 3001 and the RAR never reaches the gateway")
	}
}

// syTestAccountS mocks AccountSv1.GetAccount for the Sy tests
type syTestAccountS struct {
	mu    sync.Mutex                // protects acnts
	acnts map[string]*utils.Account // tenant:ID => account
}

func (a *syTestAccountS) GetAccount(_ context.Context, args *utils.TenantIDWithAPIOpts, rply *utils.Account) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	acnt, has := a.acnts[args.TenantID.TenantID()] // the requested account
	if !has {
		return utils.ErrNotFound
	}
	*rply = *acnt.Clone()
	return nil
}

// setUnits changes the units of the balance and returns the summary of the change, as AccountS sends it to ThresholdS
func (a *syTestAccountS) setUnits(tntID, balID string, units int64) *utils.AccountSummary {
	a.mu.Lock()
	defer a.mu.Unlock()
	initial := a.acnts[tntID].AccountBalancesBackup()
	a.acnts[tntID].Balances[balID].Units = utils.NewDecimal(units, 0)
	return a.acnts[tntID].AsAccountSummary(initial)
}

// syTestAccount returns an account having DATA and MONEY balances
func syTestAccount(id string, data, money int64) *utils.Account {
	return &utils.Account{
		Tenant: "cgrates.org",
		ID:     id,
		Balances: map[string]*utils.Balance{
			"DATA":  {ID: "DATA", Type: utils.MetaAbstract, Units: utils.NewDecimal(data, 0)},
			"MONEY": {ID: "MONEY", Type: utils.MetaConcrete, Units: utils.NewDecimal(money, 0)},
		},
	}
}

// syTestCfgTpl is the configuration of the Sy tests, the policy counter statuses being described by the
// request fields of the SLR processors, the listener address being filled in. The account 1009 is handled
// by a processor without policies and the account 1003 by a processor using the default policy of *slr.
const syTestCfgTpl = `{
"general": {"defaultTenant": "cgrates.org"},
"diameterAgent": {
	"enabled": true,
	"listeners": [{"address": "%s", "network": "tcp"}],
	"dictionariesPath": "",
	"originHost": "ocs.cgrates.org",
	"originRealm": "cgrates.org",
	"conns": {
		"*sessions": [],
		"*accounts": [{"connIDs": ["*internal"]}],
		"*admins": [{"connIDs": ["*internal"]}],
		"*thresholds": [{"connIDs": ["*internal"]}]
	},
	"requestProcessors": [
		{
			"id": "SyNoPolicies",
			"filters": ["*string:~*vars.*cmd:SLR", "*string:~*req.Subscription-Id.Subscription-Id-Data:1009"],
			"flags": ["*none"],
			"requestFields": [
				{"tag": "Sy", "path": "*opts.*sy", "type": "*constant", "value": "true"},
				{"tag": "OriginID", "path": "*opts.*originID", "type": "*variable", "value": "~*req.Session-Id"},
				{"tag": "Account", "path": "*cgreq.Account", "type": "*variable", "value": "~*req.Subscription-Id.Subscription-Id-Data"}
			],
			"replyFields": [
				{"tag": "SLA", "type": "*template", "value": "*sla"}
			]
		},
		{
			"id": "SyDefaultPolicy",
			"filters": ["*string:~*vars.*cmd:SLR", "*string:~*req.Subscription-Id.Subscription-Id-Data:1003"],
			"flags": ["*none"],
			"requestFields": [
				{"tag": "SLR", "type": "*template", "value": "*slr"}
			],
			"replyFields": [
				{"tag": "SLA", "type": "*template", "value": "*sla"}
			]
		},
		{
			"id": "SyInitial",
			"filters": ["*string:~*vars.*cmd:SLR", "*string:~*req.SL-Request-Type:0"],
			"flags": ["*none"],
			"requestFields": [
				{"tag": "SLR", "type": "*template", "value": "*slr"},
				{"tag": "Policies", "type": "*template", "value": "SY_POLICIES"}
			],
			"replyFields": [
				{"tag": "SLA", "type": "*template", "value": "*sla"}
			]
		},
		{
			"id": "SyIntermediate",
			"filters": ["*string:~*vars.*cmd:SLR", "*string:~*req.SL-Request-Type:1"],
			"flags": ["*none"],
			"requestFields": [
				{"tag": "SLR", "type": "*template", "value": "*slr"},
				{"tag": "Policies", "type": "*template", "value": "SY_POLICIES"}
			],
			"replyFields": [
				{"tag": "SLA", "type": "*template", "value": "*sla"}
			]
		},
		{
			"id": "SyTerminate",
			"filters": ["*string:~*vars.*cmd:STR", "*string:~*vars.*appid:16777302"],
			"flags": ["*none"],
			"requestFields": [
				{"tag": "STR", "type": "*template", "value": "*str"}
			],
			"replyFields": [
				{"tag": "STA", "type": "*template", "value": "*sta"}
			]
		},
		{
			"id": "SyNotification",
			"filters": ["*string:~*vars.*cmd:SNR"],
			"flags": ["*none"],
			"requestFields": [
				{"tag": "Sy", "path": "*opts.*sy", "type": "*constant", "value": "true"}
			],
			"replyFields": [
				{"tag": "SNR", "type": "*template", "value": "*snr"}
			]
		}
	]
},
"templates": {
	"SY_POLICIES": [
		{"tag": "DataValid", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.data_quota.valid",
			"type": "*group", "value": "*gt:~*asm.BalanceSummaries.DATA.Units:0"},
		{"tag": "DataExhausted", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.data_quota.exhausted",
			"type": "*group", "value": "*lte:~*asm.BalanceSummaries.DATA.Units:0"},
		{"tag": "CreditNormal", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.credit.normal",
			"type": "*group", "value": "*gte:~*asm.BalanceSummaries.MONEY.Units:10"},
		{"tag": "CreditLow", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.credit.low",
			"type": "*group", "value": "*lt:~*asm.BalanceSummaries.MONEY.Units:10"},
		{"tag": "CreditLowNotZero", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.credit.low",
			"type": "*group", "value": "*gt:~*asm.BalanceSummaries.MONEY.Units:0"},
		{"tag": "CreditEmpty", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.credit.empty",
			"type": "*group", "value": "*lte:~*asm.BalanceSummaries.MONEY.Units:0"},
		{"tag": "DataQuotaValidChanged", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.data_quota.valid",
			"type": "*group", "value": "*noteq:~*req.BalanceSummaries.DATA.Initial:~*req.BalanceSummaries.DATA.Units"},
		{"tag": "DataQuotaExhaustedChanged", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.data_quota.exhausted",
			"type": "*group", "value": "*noteq:~*req.BalanceSummaries.DATA.Initial:~*req.BalanceSummaries.DATA.Units"},
		{"tag": "CreditNormalChanged", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.credit.normal",
			"type": "*group", "value": "*noteq:~*req.BalanceSummaries.MONEY.Initial:~*req.BalanceSummaries.MONEY.Units"},
		{"tag": "CreditLowChanged", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.credit.low",
			"type": "*group", "value": "*noteq:~*req.BalanceSummaries.MONEY.Initial:~*req.BalanceSummaries.MONEY.Units"},
		{"tag": "CreditEmptyChanged", "filters": ["*notempty:~*cgreq.Account:"], "path": "*opts.*syPolicies.credit.empty",
			"type": "*group", "value": "*noteq:~*req.BalanceSummaries.MONEY.Initial:~*req.BalanceSummaries.MONEY.Units"}
	]
},
"admins": {"enabled": true},
"accounts": {"enabled": true},
"thresholds": {
	"enabled": true,
	"storeInterval": "-1",
	"conns": {"*actions": [{"connIDs": ["*internal"]}]}
}
}`

// syTestAdminS mocks AdminS setting the thresholds of the Sy sessions, clearing the threshold caches as AdminS does
type syTestAdminS struct {
	dm     *engine.DataManager // DataDB of the thresholds
	cacheS *engine.CacheS      // cache of DataDB
}

func (a *syTestAdminS) SetThresholdProfile(ctx context.Context, args *utils.ThresholdProfileWithAPIOpts, rply *string) error {
	if err := syTestCheckEventSource(args.APIOpts); err != nil {
		return err
	}
	if err := a.dm.SetThresholdProfile(ctx, args.ThresholdProfile, true); err != nil {
		return err
	}
	a.clearCache()
	*rply = utils.OK
	return nil
}

func (a *syTestAdminS) RemoveThresholdProfile(ctx context.Context, args *utils.TenantIDWithAPIOpts, rply *string) error {
	if err := syTestCheckEventSource(args.APIOpts); err != nil {
		return err
	}
	if err := a.dm.RemoveThresholdProfile(ctx, args.Tenant, args.ID, true); err != nil {
		return err
	}
	a.clearCache()
	*rply = utils.OK
	return nil
}

// clearCache clears the cached thresholds, profiles and their indexes
// syTestCheckEventSource returns an error if the APIOpts of the call do not name DiameterAgent as event source
func syTestCheckEventSource(opts map[string]any) error {
	if src := opts[utils.MetaEventSource]; src != utils.DiameterAgent {
		return fmt.Errorf("expected %s <%s>, received <%v>", utils.MetaEventSource, utils.DiameterAgent, src)
	}
	return nil
}

func (a *syTestAdminS) clearCache() {
	a.cacheS.Clear([]string{utils.CacheThresholdProfiles, utils.CacheThresholds,
		utils.CacheThresholdFilterIndexes})
}

// syTestActionS mocks ActionS executing the *publishEvent action of the triggered thresholds
type syTestActionS struct {
	da func() *DiameterAgent // agent the action publishes to
}

func (aS *syTestActionS) Call(ctx context.Context, serviceMethod string, args, reply any) error {
	if serviceMethod != utils.ActionSv1ExecuteActions {
		return utils.ErrNotImplemented
	}
	cgrEv := args.(*utils.CGREvent) // event of the triggered threshold
	return aS.da().V1PublishEvent(ctx, &utils.CGREvent{
		Tenant:  cgrEv.Tenant,
		ID:      cgrEv.ID,
		Event:   cgrEv.Event,
		APIOpts: maps.Clone(cgrEv.APIOpts),
	}, reply.(*string))
}

// Sy values used within the tests
const (
	syTestSLRInitial         int32  = 0 // SL-Request-Type INITIAL_REQUEST
	syTestSLRIntermediate    int32  = 1 // SL-Request-Type INTERMEDIATE_REQUEST
	syTestVendor3GPP         uint32 = 10415
	syTestUnknownPCs         uint32 = 5570 // DIAMETER_ERROR_UNKNOWN_POLICY_COUNTERS
	syTestNoAvailablePCs     uint32 = 4241 // DIAMETER_ERROR_NO_AVAILABLE_POLICY_COUNTERS
	syTestInvalidAVPValue    uint32 = 5004 // DIAMETER_INVALID_AVP_VALUE
	syTestPCRFHost                  = "pcrf.test.org"
	syTestPCRFRealm                 = "test.org"
	syTestSLRequestTypeAVP          = "SL-Request-Type"
	syTestTerminationCauseOK        = 1 // DIAMETER_LOGOUT
)

// syTestEnv is a DiameterAgent with *sy request processors and a PCRF connected to it
type syTestEnv struct {
	t       *testing.T             // test failing on errors
	cfg     *config.CGRConfig      // configuration of DiameterAgent
	thdS    *thresholds.ThresholdS // ThresholdS matching the accounts
	dm      *engine.DataManager    // DataDB of the Sy sessions, kept over restarts
	cacheS  *engine.CacheS         // cache of DataDB, created once as it is shared with the running ThresholdS
	acntS   *syTestAccountS        // mocked AccountS
	da      *DiameterAgent         // agent under test
	stopDA  chan struct{}          // stops the agent
	daDone  chan struct{}          // closed once ListenAndServe returned
	addr    string                 // listener address of the agent
	conn    diam.Conn              // connection of the PCRF
	answrs  chan *diam.Message     // SLAs and STAs received by the PCRF
	snrs    chan *diam.Message     // SNRs received by the PCRF
	snaLck  sync.Mutex             // protects snaCode
	snaCode uint32                 // result code the PCRF answers the SNRs with
}

// syTestFreeAddr returns a local TCP address which is free to listen on
func syTestFreeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen(utils.TCP, "127.0.0.1:0") // listener reserving the address
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// syTestDictOnce loads the Sy dictionary only once, the default dictionary refusing commands loaded twice
var syTestDictOnce sync.Once

// syTestLoadDict loads the Sy dictionary shipped with the dictionaries into the default dictionary,
// as DiameterAgent does out of its dictionaries path, used by both DiameterAgent and the PCRF
func syTestLoadDict(t *testing.T) {
	t.Helper()
	var err error // error loading the dictionary
	syTestDictOnce.Do(func() {
		if _, err = dict.Default.FindCommand(syAppID, syCmdSpendingLimit); err == nil {
			return // already loaded by another test out of a dictionaries path
		}
		err = dict.Default.LoadFile(filepath.Join("..", "data", "diameter", "dict", "base", "sy.xml"))
	})
	if err != nil {
		t.Fatal(err)
	}
}

// newSyTestEnv starts DiameterAgent with the accounts 1001 and 1003 available in AccountS, then connects the PCRF
func newSyTestEnv(t *testing.T) *syTestEnv {
	t.Helper()
	syTestLoadDict(t)
	env := &syTestEnv{t: t, addr: syTestFreeAddr(t), snaCode: diam.Success}
	var err error
	if env.cfg, err = config.NewCGRConfigFromJSONStringWithDefaults(fmt.Sprintf(syTestCfgTpl, env.addr)); err != nil {
		t.Fatal(err)
	}
	idb, err := engine.NewInternalDB(nil, env.cfg.DbCfg().Items) // DataDB of the Sy sessions
	if err != nil {
		t.Fatal(err)
	}
	env.dm = engine.NewDataManager(engine.NewDBConnManager(
		map[string]engine.DataDB{utils.MetaDefault: idb}, env.cfg.DbCfg()), env.cfg, nil, engine.NewLocker(env.cfg))
	env.cacheS = engine.NewCacheS(env.cfg, env.dm, nil, nil, engine.NewLocker(env.cfg))
	env.dm.SetCache(env.cacheS)
	env.acntS = &syTestAccountS{acnts: map[string]*utils.Account{
		"cgrates.org:1001": syTestAccount("1001", 1024, 100),
		"cgrates.org:1003": syTestAccount("1003", 1024, 100),
	}}
	env.startDA()
	env.dialPCRF()
	return env
}

// newDA creates DiameterAgent connected internally to ThresholdS and to the mocked AccountS, AdminS and ActionS
func (env *syTestEnv) newDA() *DiameterAgent {
	env.t.Helper()
	cacheS := env.cacheS // cache of DataDB
	connMgr := engine.NewConnManager(env.cfg)
	connMgr.SetCache(cacheS)
	srv, err := birpc.NewService(env.acntS, utils.AccountSv1, true) // AccountS service
	if err != nil {
		env.t.Fatal(err)
	}
	acntCh := make(chan birpc.ClientConnector, 1) // internal connection towards AccountS
	acntCh <- srv
	connMgr.AddInternalConn(utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAccounts), utils.AccountSv1, acntCh)
	fltrS := engine.NewFilterS(env.cfg, connMgr, env.dm) // filters of DiameterAgent and ThresholdS
	env.thdS = thresholds.NewThresholdService(env.cfg, env.dm, cacheS, fltrS, connMgr)
	thdSrv, err := birpc.NewServiceWithMethodsRename(env.thdS, utils.ThresholdSv1, true,
		func(oldFn string) string { return strings.TrimPrefix(oldFn, utils.V1Prfx) }) // ThresholdS service
	if err != nil {
		env.t.Fatal(err)
	}
	thdCh := make(chan birpc.ClientConnector, 1) // internal connection towards ThresholdS
	thdCh <- thdSrv
	connMgr.AddInternalConn(utils.ConcatenatedKey(utils.MetaInternal, utils.MetaThresholds), utils.ThresholdSv1, thdCh)
	admSrv, err := birpc.NewService(&syTestAdminS{dm: env.dm, cacheS: cacheS}, utils.AdminSv1, true) // AdminS service
	if err != nil {
		env.t.Fatal(err)
	}
	admCh := make(chan birpc.ClientConnector, 1) // internal connection towards AdminS
	admCh <- admSrv
	connMgr.AddInternalConn(utils.ConcatenatedKey(utils.MetaInternal, utils.MetaAdminS), utils.AdminSv1, admCh)
	actCh := make(chan birpc.ClientConnector, 1) // internal connection towards ActionS
	actCh <- &syTestActionS{da: func() *DiameterAgent { return env.da }}
	connMgr.AddInternalConn(utils.ConcatenatedKey(utils.MetaInternal, utils.MetaActions), utils.ActionSv1, actCh)
	da, err := NewDiameterAgent(env.cfg, cacheS, fltrS,
		connMgr, engine.NewCaps(0, utils.MetaBusy), env.dm)
	if err != nil {
		env.t.Fatal(err)
	}
	return da
}

// startDA starts DiameterAgent and waits for its listener
func (env *syTestEnv) startDA() {
	env.da = env.newDA()
	env.stopDA = make(chan struct{})
	env.daDone = make(chan struct{})
	go func(da *DiameterAgent, stop, done chan struct{}) {
		da.ListenAndServe(stop)
		close(done)
	}(env.da, env.stopDA, env.daDone)
	for range 100 {
		if c, err := net.Dial(utils.TCP, env.addr); err == nil {
			c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	env.t.Fatal("DiameterAgent not listening")
}

// stop disconnects the PCRF and stops DiameterAgent, waiting for its listener to be released
func (env *syTestEnv) stop() {
	if env.conn != nil {
		env.conn.Close()
	}
	close(env.stopDA)
	select {
	case <-env.daDone:
	case <-time.After(5 * time.Second):
		env.t.Fatal("DiameterAgent did not stop")
	}
}

// restartDA starts a new DiameterAgent with the same DataDB, as after a process restart,
// on a new address so it does not depend on the old socket being released
func (env *syTestEnv) restartDA() {
	env.t.Helper()
	env.stop()
	env.conn = nil
	env.addr = syTestFreeAddr(env.t)
	env.cfg.DiameterAgentCfg().Listeners[0].Address = env.addr
	env.startDA()
}

// run is t.Run with the environment failing the subtest instead of the parent test
func (env *syTestEnv) run(t *testing.T, name string, f func(t *testing.T)) {
	t.Run(name, func(st *testing.T) {
		env.t = st
		defer func() { env.t = t }()
		f(st)
	})
}

// waitPeers waits for DiameterAgent to have the number of peers connected
func (env *syTestEnv) waitPeers(n int) {
	env.t.Helper()
	for range 100 {
		env.da.peersLck.Lock()
		nPeers := len(env.da.peers) // peers connected to the agent
		env.da.peersLck.Unlock()
		if nPeers == n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	env.t.Fatalf("expected %d peers connected", n)
}

// dialPCRF connects the PCRF to DiameterAgent, the PCRF answering the SNRs with snaCode
func (env *syTestEnv) dialPCRF() {
	env.t.Helper()
	env.answrs = make(chan *diam.Message, 10)
	env.snrs = make(chan *diam.Message, 10)
	mux := sm.New(&sm.Settings{
		OriginHost:       syTestPCRFHost,
		OriginRealm:      syTestPCRFRealm,
		ProductName:      "PCRF",
		HostIPAddresses:  []datatype.Address{datatype.Address(net.ParseIP("127.0.0.1"))},
		FirmwareRevision: 1,
	}) // handlers of the PCRF
	for _, cmd := range []string{"SLA", "STA"} {
		mux.HandleFunc(cmd, func(_ diam.Conn, m *diam.Message) { env.answrs <- m })
	}
	mux.HandleFunc(utils.SNR, func(c diam.Conn, m *diam.Message) {
		env.snaLck.Lock()
		code := env.snaCode // result code to answer with
		env.snaLck.Unlock()
		env.snrs <- m
		sna := m.Answer(code)
		sessID, _ := m.FindAVP(avp.SessionID, dict.UndefinedVendorID) // Session-Id of the SNR
		sna.AddAVP(sessID)
		sna.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity(syTestPCRFHost))
		sna.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity(syTestPCRFRealm))
		sna.WriteTo(c)
	})
	cli := &sm.Client{
		Dict:               dict.Default,
		Handler:            mux,
		RetransmitInterval: time.Second,
		AuthApplicationID: []*diam.AVP{
			diam.NewAVP(avp.AuthApplicationID, avp.Mbit, 0, datatype.Unsigned32(syAppID)),
		},
	} // client of the PCRF
	var err error
	if env.conn, err = cli.DialNetwork(utils.TCP, env.addr); err != nil {
		env.t.Fatal(err)
	}
	env.waitPeers(1)
}

// setSNACode changes the result code the PCRF answers the SNRs with
func (env *syTestEnv) setSNACode(code uint32) {
	env.snaLck.Lock()
	env.snaCode = code
	env.snaLck.Unlock()
}

// newSyRequest creates a request of the PCRF towards DiameterAgent
func (env *syTestEnv) newSyRequest(cmd uint32, sessID string) *diam.Message {
	return env.newSyRequestFrom(cmd, sessID, syTestPCRFHost)
}

// newSyRequestFrom builds a Sy request having the Origin-Host of another PCRF
func (env *syTestEnv) newSyRequestFrom(cmd uint32, sessID, originHost string) *diam.Message {
	m := diam.NewRequest(cmd, syAppID, dict.Default) // the request
	m.Header.CommandFlags |= diam.ProxiableFlag
	m.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String(sessID))
	m.NewAVP(avp.AuthApplicationID, avp.Mbit, 0, datatype.Unsigned32(syAppID))
	m.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity(originHost))
	m.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity(syTestPCRFRealm))
	m.NewAVP(avp.DestinationRealm, avp.Mbit, 0, datatype.DiameterIdentity("cgrates.org"))
	return m
}

// sendSLR sends the Spending-Limit-Request and returns its answer
func (env *syTestEnv) sendSLR(sessID string, reqType int32, acntID string, pcIDs ...string) *diam.Message {
	env.t.Helper()
	m := env.newSyRequest(syCmdSpendingLimit, sessID) // the SLR
	m.NewAVP(syTestSLRequestTypeAVP, avp.Mbit|avp.Vbit, syTestVendor3GPP, datatype.Enumerated(reqType))
	if acntID != utils.EmptyString {
		m.NewAVP(avp.SubscriptionID, avp.Mbit, 0, &diam.GroupedAVP{AVP: []*diam.AVP{
			diam.NewAVP(avp.SubscriptionIDType, avp.Mbit, 0, datatype.Enumerated(0)), // END_USER_E164
			diam.NewAVP(avp.SubscriptionIDData, avp.Mbit, 0, datatype.UTF8String(acntID)),
		}})
	}
	for _, pcID := range pcIDs {
		m.NewAVP(utils.PolicyCounterIdentifier, avp.Mbit|avp.Vbit, syTestVendor3GPP, datatype.UTF8String(pcID))
	}
	return env.request(m)
}

// sendSTR sends the Session-Termination-Request and returns its answer
func (env *syTestEnv) sendSTR(sessID string) *diam.Message {
	env.t.Helper()
	m := env.newSyRequest(diam.SessionTermination, sessID) // the STR
	m.NewAVP(avp.TerminationCause, avp.Mbit, 0, datatype.Enumerated(syTestTerminationCauseOK))
	return env.request(m)
}

// request sends the request and waits for its answer
func (env *syTestEnv) request(m *diam.Message) *diam.Message {
	env.t.Helper()
	if _, err := m.WriteTo(env.conn); err != nil {
		env.t.Fatal(err)
	}
	select {
	case a := <-env.answrs:
		if a.Header.HopByHopID != m.Header.HopByHopID {
			env.t.Fatalf("answer for another request: %s", a)
		}
		return a
	case <-time.After(3 * time.Second):
		env.t.Fatal("timeout waiting for answer")
	}
	return nil
}

// nextSNR returns the next SNR received by the PCRF
func (env *syTestEnv) nextSNR() *diam.Message {
	env.t.Helper()
	select {
	case snr := <-env.snrs:
		return snr
	case <-time.After(3 * time.Second):
		env.t.Fatal("no SNR received")
	}
	return nil
}

// expectNoSNR checks that the PCRF does not receive any SNR
func (env *syTestEnv) expectNoSNR() {
	env.t.Helper()
	select {
	case snr := <-env.snrs:
		env.t.Fatalf("unexpected SNR: %s", snr)
	case <-time.After(100 * time.Millisecond):
	}
}

// publish informs DiameterAgent about the account change with the message of the
// triggered threshold, as the *publishEvent action does
func (env *syTestEnv) publish(acnt *utils.AccountSummary, msg string) error {
	var rply string // reply of the API
	return env.da.V1PublishEvent(context.Background(),
		acnt.AsCGREvent(map[string]any{utils.OptsThresholdMessage: msg}), &rply)
}

// syTestReports returns the Policy-Counter-Status-Reports of the message as Policy-Counter-Identifier => Policy-Counter-Status
func syTestReports(t *testing.T, m *diam.Message) map[string]string {
	t.Helper()
	rptAVPs, err := m.FindAVPsWithPath([]any{utils.PolicyCounterStatusReport},
		dict.UndefinedVendorID) // reports within the message
	if err != nil {
		t.Fatal(err)
	}
	rcv := make(map[string]string) // the received statuses
	for _, rptAVP := range rptAVPs {
		var pcID, status string // content of the report
		for _, gAVP := range rptAVP.Data.(*diam.GroupedAVP).AVP {
			dAVP, err := m.Dictionary().FindAVPWithVendor(m.Header.ApplicationID,
				gAVP.Code, gAVP.VendorID) // dictionary definition of the AVP within the report
			if err != nil {
				t.Fatal(err)
			}
			val, err := diamAVPAsString(gAVP) // value of the AVP within the report
			if err != nil {
				t.Fatal(err)
			}
			switch dAVP.Name {
			case utils.PolicyCounterIdentifier:
				pcID = val
			case utils.PolicyCounterStatus:
				status = val
			}
		}
		if _, has := rcv[pcID]; has {
			t.Fatalf("duplicated report for %q in %s", pcID, m)
		}
		rcv[pcID] = status
	}
	return rcv
}

// syTestCheckResult checks the Result-Code or Experimental-Result-Code of the answer
func syTestCheckResult(t *testing.T, m *diam.Message, exp uint32) {
	t.Helper()
	if rc, err := syResultCode(m); err != nil {
		t.Fatal(err)
	} else if rc != exp {
		t.Fatalf("expected result code %d, received %d in %s", exp, rc, m)
	}
}

// syTestSessionID returns the ID of the Sy session opened by the PCRF with the Session-Id
func syTestSessionID(originID string) string {
	return utils.ConcatenatedKey(originID, syTestPCRFHost)
}

// checkStored checks the session kept in memory by DiameterAgent and its copy stored in DataDB,
// both subscribing to the policy counters
// checkStored checks the session in memory and in DataDB: its subscribed policy counters and the
// statuses last reported to the PCRF. The statuses are stored once the SNA arrives, so they are waited for.
func (env *syTestEnv) checkStored(t *testing.T, originID string, statuses map[string]string, pcIDs ...string) {
	t.Helper()
	var errMsg string
	for range 100 {
		if errMsg = env.storedDiff(t, originID, statuses, pcIDs); errMsg == "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(errMsg)
}

// storedDiff describes how the session differs from the expected one, empty if it does not
func (env *syTestEnv) storedDiff(t *testing.T, originID string, statuses map[string]string, pcIDs []string) string {
	inMemory, stored := env.sessions(t, originID)
	for _, s := range []*utils.CGREvent{inMemory, stored} {
		if s == nil {
			return fmt.Sprintf("session %s missing, in memory: %s, in DataDB: %s",
				syTestSessionID(originID), utils.ToJSON(inMemory), utils.ToJSON(stored))
		}
		if rcv := slices.Sorted(maps.Keys(syPolicyStatuses(s))); !reflect.DeepEqual(syTestSorted(pcIDs), rcv) &&
			(len(pcIDs) != 0 || len(rcv) != 0) {
			return fmt.Sprintf("expected subscribed counters %v, received %v", pcIDs, rcv)
		}
		rcv := make(map[string]string)
		if err := syParseMessage(utils.IfaceAsString(s.APIOpts[utils.MetaPolicyCounters]), rcv); err != nil {
			return err.Error()
		}
		if !reflect.DeepEqual(statuses, rcv) && (len(statuses) != 0 || len(rcv) != 0) {
			return fmt.Sprintf("expected statuses %s, received %s", utils.ToJSON(statuses), utils.ToJSON(rcv))
		}
	}
	return ""
}

// waitRemoved waits for the session to be removed from memory and from DataDB
func (env *syTestEnv) waitRemoved(t *testing.T, originID string) {
	t.Helper()
	var inMemory, stored *utils.CGREvent
	for range 100 {
		if inMemory, stored = env.sessions(t, originID); inMemory == nil && stored == nil {
			return
		}
		time.Sleep(10 * time.Millisecond) // the session is removed after the SNA
	}
	t.Fatalf("expected session %s to be removed, received: %s, %s",
		syTestSessionID(originID), utils.ToJSON(inMemory), utils.ToJSON(stored))
}

// sessions returns the session kept in memory by DiameterAgent and its copy stored in DataDB
func (env *syTestEnv) sessions(t *testing.T, originID string) (inMemory, stored *utils.CGREvent) {
	t.Helper()
	sessID := syTestSessionID(originID)                          // ID of the session
	ss, err := env.dm.GetSySlSubscriptions(context.Background()) // sessions stored in DataDB
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range ss {
		if s.Tenant == "cgrates.org" && s.ID == sessID {
			stored = s
		}
	}
	return env.da.sy.getSession("cgrates.org", sessID), stored
}

// syTestThID returns the ID of the threshold of the policy counter status within the Sy session opened by the PCRF
func syTestThID(originID, pcID, status string) string {
	return syThresholdID(syTestSessionID(originID), pcID, status)
}

// syTestCheckExpiry checks that the threshold filters end with the *ai filter expiring the threshold
// in 30 days and removes it from the profile, so the rest of the profile can be compared exactly
func syTestCheckExpiry(t *testing.T, thPrf *utils.ThresholdProfile) {
	t.Helper()
	prefix := "*ai:*now:|" // the threshold matches only until the end time
	idx := slices.IndexFunc(thPrf.FilterIDs, func(fltrID string) bool { return strings.HasPrefix(fltrID, prefix) })
	if idx == -1 {
		t.Fatalf("no expiry filter in %v", thPrf.FilterIDs)
	}
	end, err := time.Parse(time.RFC3339, strings.TrimPrefix(thPrf.FilterIDs[idx], prefix))
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(end); left < syThresholdTTL-time.Minute || left > syThresholdTTL {
		t.Errorf("threshold expires in %v, expected %v", left, syThresholdTTL)
	}
	thPrf.FilterIDs = slices.Delete(thPrf.FilterIDs, idx, idx+1)
}

// checkHits checks the hits of the thresholds, -1 expecting the threshold to be removed
func (env *syTestEnv) checkHits(t *testing.T, exp map[string]int) {
	t.Helper()
	for thID, expHits := range exp {
		var hits int // hits of the threshold, -1 if missing
		for range 100 {
			hits = -1
			var thd utils.Threshold // read through ThresholdS, holding the lock of the threshold
			if err := env.thdS.V1GetThreshold(context.Background(), &utils.TenantIDWithAPIOpts{
				TenantID: &utils.TenantID{Tenant: "cgrates.org", ID: thID}}, &thd); err == nil {
				hits = thd.Hits
			} else if err.Error() != utils.ErrNotFound.Error() {
				t.Fatal(err)
			}
			if hits == expHits {
				break
			}
			time.Sleep(10 * time.Millisecond) // the thresholds may still be processed
		}
		if hits != expHits {
			t.Errorf("threshold %s: expected %d hits, received %d", thID, expHits, hits)
		}
		if _, err := env.dm.GetThresholdProfile(context.Background(), "cgrates.org", thID,
			false, false, utils.NonTransactional); (err == utils.ErrNotFound) != (expHits == -1) {
			t.Errorf("threshold profile %s: unexpected error: %v", thID, err)
		}
	}
}

func TestDiameterAgentSy(t *testing.T) {
	env := newSyTestEnv(t)
	defer func() { env.stop() }()
	const sessID = "pcrf.test.org;1;1"

	env.run(t, "InitialSLRAllCounters", func(t *testing.T) {
		sla := env.sendSLR(sessID, syTestSLRInitial, "1001")
		syTestCheckResult(t, sla, diam.Success)
		exp := map[string]string{"credit": "normal", "data_quota": "valid"}
		if rcv := syTestReports(t, sla); !reflect.DeepEqual(exp, rcv) {
			t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv))
		}
		for code, exp := range map[uint32]string{
			avp.SessionID:         sessID,
			avp.AuthApplicationID: "16777302",
			avp.OriginHost:        "ocs.cgrates.org",
			avp.OriginRealm:       "cgrates.org",
		} {
			if rcv := avpAsString(sla, code); rcv != exp {
				t.Errorf("AVP %d: expected %q, received %q", code, exp, rcv)
			}
		}
		env.checkStored(t, sessID, map[string]string{"credit": "normal", "data_quota": "valid"}, "credit", "data_quota")
		s := env.da.sy.getSession("cgrates.org", syTestSessionID(sessID)) // session kept in memory
		if s == nil || s.ID != sessID+":"+syTestPCRFHost || syAccount(s) != "1001" ||
			s.Event["Session-Id"] != sessID ||
			s.Event["Origin-Host"] != syTestPCRFHost || s.Event["Origin-Realm"] != syTestPCRFRealm ||
			s.APIOpts[utils.MetaOriginID] != sessID ||
			s.APIOpts[utils.MetaRemoteHost] != syTestPCRFHost ||
			s.APIOpts[utils.MetaRemoteRealm] != syTestPCRFRealm {
			t.Errorf("unexpected session: %s", utils.ToJSON(s))
		}
		// a threshold for every status, the ones of the current statuses matched by the SLR
		env.checkHits(t, map[string]int{
			syTestThID(sessID, "data_quota", "valid"):     1,
			syTestThID(sessID, "data_quota", "exhausted"): 0,
			syTestThID(sessID, "credit", "normal"):        1,
			syTestThID(sessID, "credit", "low"):           0,
			syTestThID(sessID, "credit", "empty"):         0,
		})
		thPrf, err := env.dm.GetThresholdProfile(context.Background(), "cgrates.org",
			syTestThID(sessID, "credit", "low"), false, false, utils.NonTransactional) // threshold having two filters
		if err != nil {
			t.Fatal(err)
		}
		syTestCheckExpiry(t, thPrf)
		if exp := (&utils.ThresholdProfile{
			Tenant: "cgrates.org",
			ID:     syTestThID(sessID, "credit", "low"),
			FilterIDs: []string{"*string:~*req.ID:1001", "*string:~*opts.*eventType:*account",
				"*lt:~*asm.BalanceSummaries.MONEY.Units:10", "*gt:~*asm.BalanceSummaries.MONEY.Units:0",
				"*noteq:~*req.BalanceSummaries.MONEY.Initial:~*req.BalanceSummaries.MONEY.Units"},
			MaxHits:          -1,
			ActionProfileIDs: []string{utils.MetaPublishEvent},
			Async:            true,
			Opts:             map[string]any{utils.OptsSyThresholdID: syTestThID(sessID, "credit", "low")},
			Message:          "credit:low",
		}); !reflect.DeepEqual(exp, thPrf) {
			t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(thPrf))
		}
		env.expectNoSNR() // the current statuses are reported within the SLA only
	})

	env.run(t, "RepeatedInitialSLR", func(t *testing.T) {
		// TS 29.219 4.5.1.3: initial SLR for an existing Sy session
		sla := env.sendSLR(sessID, syTestSLRInitial, "1002")
		syTestCheckResult(t, sla, syTestInvalidAVPValue)
		if rcv := syTestReports(t, sla); len(rcv) != 0 {
			t.Errorf("unexpected reports: %s", utils.ToJSON(rcv))
		}
		rtAVPs, err := sla.FindAVPsWithPath([]any{avp.FailedAVP, syTestSLRequestTypeAVP},
			dict.UndefinedVendorID) // SL-Request-Type within the Failed-AVP
		if err != nil {
			t.Fatal(err)
		}
		if len(rtAVPs) != 1 {
			t.Fatalf("expected the SL-Request-Type within the Failed-AVP, received: %s", sla)
		}
		if rt, err := diamAVPAsString(rtAVPs[0]); err != nil {
			t.Fatal(err)
		} else if rt != "0" {
			t.Errorf("expected SL-Request-Type 0 within the Failed-AVP, received %s", rt)
		}
		// the existing session is kept as it was
		env.checkStored(t, sessID, map[string]string{"credit": "normal", "data_quota": "valid"}, "credit", "data_quota")
		if s := env.da.sy.getSession("cgrates.org", syTestSessionID(sessID)); syAccount(s) != "1001" {
			t.Errorf("session changed: %s", utils.ToJSON(s))
		}
	})

	env.run(t, "SameSessionIdOtherOriginHost", func(t *testing.T) {
		// the Session-Id together with the Origin-Host identifies the Sy session
		const otherPCRF = "pcrf2.test.org"
		slr := env.newSyRequestFrom(syCmdSpendingLimit, sessID, otherPCRF) // initial SLR of the other PCRF
		slr.NewAVP(syTestSLRequestTypeAVP, avp.Mbit|avp.Vbit, syTestVendor3GPP, datatype.Enumerated(syTestSLRInitial))
		slr.NewAVP(avp.SubscriptionID, avp.Mbit, 0, &diam.GroupedAVP{AVP: []*diam.AVP{
			diam.NewAVP(avp.SubscriptionIDType, avp.Mbit, 0, datatype.Enumerated(0)),
			diam.NewAVP(avp.SubscriptionIDData, avp.Mbit, 0, datatype.UTF8String("1001")),
		}})
		syTestCheckResult(t, env.request(slr), diam.Success)
		otherID := utils.ConcatenatedKey(sessID, otherPCRF) // ID of the session of the other PCRF
		if ids := syTestSorted(env.da.sy.sessionIDsOfAccount("cgrates.org", "1001")); !reflect.DeepEqual(ids,
			syTestSorted([]string{syTestSessionID(sessID), otherID})) {
			t.Errorf("expected both sessions, received: %v", ids)
		}
		env.checkHits(t, map[string]int{syThresholdID(otherID, "credit", "normal"): 1})
		str := env.newSyRequestFrom(diam.SessionTermination, sessID, otherPCRF) // STR of the other PCRF
		str.NewAVP(avp.TerminationCause, avp.Mbit, 0, datatype.Enumerated(syTestTerminationCauseOK))
		syTestCheckResult(t, env.request(str), diam.Success)
		if s := env.da.sy.getSession("cgrates.org", otherID); s != nil {
			t.Errorf("session of the other PCRF not removed: %s", utils.ToJSON(s))
		}
		// the thresholds of the other session are removed, the ones of the first PCRF are untouched
		env.checkHits(t, map[string]int{
			syThresholdID(otherID, "data_quota", "valid"): -1,
			syThresholdID(otherID, "credit", "normal"):    -1,
			syTestThID(sessID, "credit", "normal"):        1,
		})
		env.checkStored(t, sessID, map[string]string{"credit": "normal", "data_quota": "valid"}, "credit", "data_quota")
	})

	env.run(t, "InitialSLRErrors", func(t *testing.T) {
		syTestCheckResult(t, env.sendSLR("pcrf.test.org;1;3", syTestSLRInitial, "1001", "data_quota", "unknown"),
			syTestUnknownPCs)
		syTestCheckResult(t, env.sendSLR("pcrf.test.org;1;4", syTestSLRInitial, "1001", "voice_quota"),
			syTestUnknownPCs) // no policy defining its statuses
		syTestCheckResult(t, env.sendSLR("pcrf.test.org;1;5", syTestSLRInitial, utils.EmptyString),
			diam.UnableToComply) // mandatory Subscription-Id missing
		syTestCheckResult(t, env.sendSLR("pcrf.test.org;1;6", syTestSLRIntermediate, utils.EmptyString),
			diam.UnknownSessionID)
		for _, id := range []string{"pcrf.test.org;1;3", "pcrf.test.org;1;4",
			"pcrf.test.org;1;5", "pcrf.test.org;1;6"} {
			env.waitRemoved(t, id)
		}
		env.checkHits(t, map[string]int{syTestThID("pcrf.test.org;1;3", "data_quota", "valid"): -1})
	})

	env.run(t, "UnknownPolicyCountersAnswer", func(t *testing.T) {
		sla := env.sendSLR("pcrf.test.org;1;7", syTestSLRInitial, "1001", "unknown")
		if rcv := syTestReports(t, sla); len(rcv) != 0 {
			t.Errorf("unexpected reports: %s", utils.ToJSON(rcv))
		}
		if _, err := sla.FindAVP(avp.ResultCode, dict.UndefinedVendorID); err == nil {
			t.Error("Result-Code should not be present together with Experimental-Result")
		}
		vndAVPs, err := sla.FindAVPsWithPath([]any{avp.ExperimentalResult, avp.VendorID},
			dict.UndefinedVendorID) // Vendor-Id of the Experimental-Result
		if err != nil {
			t.Fatal(err)
		}
		if len(vndAVPs) != 1 {
			t.Fatalf("unexpected Vendor-Id AVPs: %v", vndAVPs)
		}
		if vnd, err := diamAVPAsString(vndAVPs[0]); err != nil {
			t.Fatal(err)
		} else if vnd != "10415" {
			t.Errorf("expected Vendor-Id 10415, received %s", vnd)
		}
	})

	env.run(t, "NoAvailablePolicyCounters", func(t *testing.T) {
		// the processor of the account sets no policy and does not use the default *slr template
		syTestCheckResult(t, env.sendSLR("pcrf.test.org;1;8", syTestSLRInitial, "1009"), syTestNoAvailablePCs)
		env.waitRemoved(t, "pcrf.test.org;1;8")
	})

	env.run(t, "SNROnStatusChange", func(t *testing.T) {
		if err := env.processAccount(env.acntS.setUnits("cgrates.org:1001", "DATA", 0)); err != nil {
			t.Fatal(err)
		}
		snr := env.nextSNR()
		if exp, rcv := map[string]string{"data_quota": "exhausted"}, syTestReports(t, snr); !reflect.DeepEqual(exp, rcv) {
			t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv)) // only the changed counter
		}
		for code, exp := range map[uint32]string{
			avp.SessionID:         sessID,
			avp.AuthApplicationID: "16777302",
			avp.DestinationHost:   syTestPCRFHost,
			avp.DestinationRealm:  syTestPCRFRealm,
			avp.OriginHost:        "ocs.cgrates.org",
			avp.OriginRealm:       "cgrates.org",
		} {
			if rcv := avpAsString(snr, code); rcv != exp {
				t.Errorf("AVP %d: expected %q, received %q", code, exp, rcv)
			}
		}
		if snr.Header.CommandFlags&diam.ProxiableFlag == 0 {
			t.Error("the P bit is not set on the SNR")
		}
		env.checkStored(t, sessID, map[string]string{"credit": "normal", "data_quota": "exhausted"}, "credit", "data_quota")
		// only the thresholds of the changed balance are triggered
		env.checkHits(t, map[string]int{
			syTestThID(sessID, "data_quota", "valid"):     1,
			syTestThID(sessID, "data_quota", "exhausted"): 1,
			syTestThID(sessID, "credit", "normal"):        1,
		})
		// no balance changed, no threshold matches
		if err := env.processAccount(env.acntS.setUnits("cgrates.org:1001", "DATA", 0)); err != utils.ErrNotFound {
			t.Fatalf("expected %v, received %v", utils.ErrNotFound, err)
		}
		env.expectNoSNR()
		// accounts without Sy sessions match no threshold
		if err := env.processAccount(syTestAccount("1005", 0, 0).AsAccountSummary(nil)); err != utils.ErrNotFound {
			t.Fatalf("expected %v, received %v", utils.ErrNotFound, err)
		}
		env.expectNoSNR()
	})

	env.run(t, "PublishEvent", func(t *testing.T) {
		// thresholds which are not created for a Sy session notify every Sy session of the account
		if err := env.publish(env.acntS.setUnits("cgrates.org:1001", "DATA", 0), "voice_quota:exhausted"); err != nil {
			t.Fatal(err)
		}
		env.expectNoSNR() // policy counter not subscribed
		if err := env.publish(syTestAccount("1005", 0, 0).AsAccountSummary(nil), "data_quota:valid"); err != nil {
			t.Fatal(err)
		}
		env.expectNoSNR() // account without Sy sessions
		if err := env.publish(env.acntS.setUnits("cgrates.org:1001", "DATA", 0), utils.EmptyString); err != nil {
			t.Fatal(err)
		}
		env.expectNoSNR() // threshold without message
		if err := env.publish(env.acntS.setUnits("cgrates.org:1001", "DATA", 0), "data_quota"); err == nil {
			t.Error("expected error for the invalid message")
		}
		// thresholds of another Sy session are ignored
		var rply string
		if err := env.da.V1PublishEvent(context.Background(), env.acntS.setUnits("cgrates.org:1001", "DATA", 0).AsCGREvent(
			map[string]any{
				utils.OptsThresholdMessage: "data_quota:valid",
				utils.OptsSyThresholdID:    syTestThID("pcrf.test.org;9;9", "data_quota", "valid"),
			}), &rply); err != nil {
			t.Fatal(err)
		}
		env.expectNoSNR()
		env.checkStored(t, sessID, map[string]string{"credit": "normal", "data_quota": "exhausted"}, "credit", "data_quota")
	})

	env.run(t, "SNAFailureKeepsStatus", func(t *testing.T) {
		env.setSNACode(diam.UnableToComply)
		if err := env.processAccount(env.acntS.setUnits("cgrates.org:1001", "MONEY", 1)); err != nil {
			t.Fatal(err)
		}
		if exp, rcv := map[string]string{"credit": "low"}, syTestReports(t, env.nextSNR()); !reflect.DeepEqual(exp, rcv) {
			t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv))
		}
		// not acknowledged: the status is not stored, so it is sent again on the next change of the balance
		env.checkStored(t, sessID, map[string]string{"credit": "normal", "data_quota": "exhausted"}, "credit", "data_quota")
		env.setSNACode(diam.Success)
		if err := env.processAccount(env.acntS.setUnits("cgrates.org:1001", "MONEY", 2)); err != nil {
			t.Fatal(err)
		}
		if exp, rcv := map[string]string{"credit": "low"}, syTestReports(t, env.nextSNR()); !reflect.DeepEqual(exp, rcv) {
			t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv))
		}
		env.checkStored(t, sessID, map[string]string{"credit": "low", "data_quota": "exhausted"}, "credit", "data_quota")
		env.checkHits(t, map[string]int{
			syTestThID(sessID, "credit", "normal"): 1,
			syTestThID(sessID, "credit", "low"):    2,
			syTestThID(sessID, "credit", "empty"):  0,
		})
	})

	env.run(t, "RecoverAfterRestart", func(t *testing.T) {
		env.restartDA() // new DiameterAgent, same DataDB
		if ids := env.da.sy.sessionIDsOfAccount("cgrates.org", "1001"); !reflect.DeepEqual(ids, []string{syTestSessionID(sessID)}) {
			t.Fatalf("session not recovered, received: %v", ids)
		}
		env.dialPCRF()
		if err := env.processAccount(env.acntS.setUnits("cgrates.org:1001", "DATA", 500)); err != nil {
			t.Fatal(err)
		}
		if exp, rcv := map[string]string{"data_quota": "valid"}, syTestReports(t, env.nextSNR()); !reflect.DeepEqual(exp, rcv) {
			t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv))
		}
		env.checkStored(t, sessID, map[string]string{"credit": "low", "data_quota": "valid"}, "credit", "data_quota")
	})

	env.run(t, "IntermediateSLR", func(t *testing.T) {
		// the account comes out of the session, the intermediate SLR not carrying the Subscription-Id
		sla := env.sendSLR(sessID, syTestSLRIntermediate, utils.EmptyString, "data_quota")
		syTestCheckResult(t, sla, diam.Success)
		// the current status, matched by the SLR
		if exp, rcv := map[string]string{"data_quota": "valid"}, syTestReports(t, sla); !reflect.DeepEqual(exp, rcv) {
			t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv))
		}
		env.checkStored(t, sessID, map[string]string{"data_quota": "valid"}, "data_quota")
		// the thresholds are re-set: the ones of credit are removed, the ones of data_quota are kept
		env.checkHits(t, map[string]int{
			syTestThID(sessID, "data_quota", "valid"):     3,
			syTestThID(sessID, "data_quota", "exhausted"): 1,
			syTestThID(sessID, "credit", "normal"):        -1,
			syTestThID(sessID, "credit", "low"):           -1,
			syTestThID(sessID, "credit", "empty"):         -1,
		})
		env.expectNoSNR()
		// credit is not subscribed anymore and DATA did not change, no threshold matches
		if err := env.processAccount(env.acntS.setUnits("cgrates.org:1001", "MONEY", 100)); err != utils.ErrNotFound {
			t.Fatalf("expected %v, received %v", utils.ErrNotFound, err)
		}
		env.expectNoSNR()
	})

	env.run(t, "STR", func(t *testing.T) {
		syTestCheckResult(t, env.sendSTR(sessID), diam.Success)
		env.waitRemoved(t, sessID)
		env.checkHits(t, map[string]int{
			syTestThID(sessID, "data_quota", "valid"):     -1,
			syTestThID(sessID, "data_quota", "exhausted"): -1,
		})
		syTestCheckResult(t, env.sendSTR(sessID), diam.UnknownSessionID)
		if ids := env.da.sy.sessionIDsOfAccount("cgrates.org", "1001"); len(ids) != 0 {
			t.Errorf("index not cleaned: %v", ids)
		}
	})

	env.run(t, "SNAUnknownSessionRemovesSession", func(t *testing.T) {
		const sessID2 = "pcrf.test.org;1;9"
		syTestCheckResult(t, env.sendSLR(sessID2, syTestSLRInitial, "1001"), diam.Success)
		env.setSNACode(diam.UnknownSessionID)
		defer env.setSNACode(diam.Success)
		if err := env.processAccount(env.acntS.setUnits("cgrates.org:1001", "DATA", 0)); err != nil {
			t.Fatal(err)
		}
		env.nextSNR()
		env.waitRemoved(t, sessID2)
		env.checkHits(t, map[string]int{syTestThID(sessID2, "data_quota", "exhausted"): -1})
	})

	env.run(t, "DefaultPolicy", func(t *testing.T) {
		// the default policy of *slr: DATA is VALID while above 0 and EXHAUSTED once it reaches 0
		const sessID3 = "pcrf.test.org;1;10"
		sla := env.sendSLR(sessID3, syTestSLRInitial, "1003")
		syTestCheckResult(t, sla, diam.Success)
		if exp, rcv := map[string]string{"DATA": "VALID"}, syTestReports(t, sla); !reflect.DeepEqual(exp, rcv) {
			t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv))
		}
		env.checkStored(t, sessID3, map[string]string{"DATA": "VALID"}, "DATA")
		env.checkHits(t, map[string]int{
			syTestThID(sessID3, "DATA", "VALID"):     1,
			syTestThID(sessID3, "DATA", "EXHAUSTED"): 0,
		})
		// each change of status is sent once, a change inside the same status sends nothing
		for _, step := range []struct {
			units  int64
			status string
		}{{0, "EXHAUSTED"}, {0, ""}, {100, "VALID"}, {50, ""}, {0, "EXHAUSTED"}} {
			// DATA not changing matches no threshold
			if err := env.processAccount(env.acntS.setUnits("cgrates.org:1003", "DATA", step.units)); err != nil &&
				err != utils.ErrNotFound {
				t.Fatalf("units %d: %v", step.units, err)
			}
			if step.status == "" {
				env.expectNoSNR()
				continue
			}
			if exp, rcv := map[string]string{"DATA": step.status}, syTestReports(t, env.nextSNR()); !reflect.DeepEqual(exp, rcv) {
				t.Errorf("units %d: expected %s, received %s", step.units, utils.ToJSON(exp), utils.ToJSON(rcv))
			}
		}
		syTestCheckResult(t, env.sendSTR(sessID3), diam.Success)
		env.checkHits(t, map[string]int{
			syTestThID(sessID3, "DATA", "VALID"):     -1,
			syTestThID(sessID3, "DATA", "EXHAUSTED"): -1,
		})
	})
}

func TestDiameterAgentSyNoPeer(t *testing.T) {
	env := newSyTestEnv(t)
	defer env.stop()
	const sessID = "pcrf.test.org;2;1"
	syTestCheckResult(t, env.sendSLR(sessID, syTestSLRInitial, "1001"), diam.Success)
	env.conn.Close()
	env.conn = nil
	env.waitPeers(0)
	if err := env.processAccount(env.acntS.setUnits("cgrates.org:1001", "DATA", 0)); err != nil {
		t.Fatal(err)
	}
	// status not reported nor stored, so it is sent on the next change
	env.checkHits(t, map[string]int{syTestThID(sessID, "data_quota", "exhausted"): 1})
	env.checkStored(t, sessID, map[string]string{"credit": "normal", "data_quota": "valid"}, "credit", "data_quota")
}

// syTestSorted sorts the Session-Ids, the index returning them in no particular order
func syTestSorted(ids []string) []string {
	slices.Sort(ids)
	return ids
}

// syTestSession returns a Sy session of the account
func syTestSession(tnt, sessID, acntID string) *utils.CGREvent {
	return &utils.CGREvent{
		Tenant:  tnt,
		ID:      sessID,
		Event:   map[string]any{utils.AccountField: acntID},
		APIOpts: map[string]any{},
	}
}

func TestDiameterAgentSyIndex(t *testing.T) {
	idx := newSyIndex()
	idx.set(syTestSession("cgrates.org", "s1", "1001"))
	idx.set(syTestSession("cgrates.org", "s2", "1001"))
	idx.set(syTestSession("cgrates.org", "s3", "1002"))
	if ids := syTestSorted(idx.sessionIDsOfAccount("cgrates.org", "1001")); !reflect.DeepEqual(ids, []string{"s1", "s2"}) {
		t.Errorf("unexpected ids: %v", ids)
	}
	// get returns a copy, changing it does not change the session
	s := idx.getSession("cgrates.org", "s1")
	if !reflect.DeepEqual(s, syTestSession("cgrates.org", "s1", "1001")) {
		t.Errorf("unexpected session: %s", utils.ToJSON(s))
	}
	sySetPolicyStatuses(s, map[string][]string{"credit": {"low"}})
	if rcv := idx.getSession("cgrates.org", "s1"); len(rcv.APIOpts) != 0 {
		t.Errorf("session changed through its copy: %s", utils.ToJSON(rcv))
	}
	if rcv := idx.getSession("cgrates.org", "unknown"); rcv != nil {
		t.Errorf("unexpected session: %s", utils.ToJSON(rcv))
	}
	// session moving to another account
	idx.set(syTestSession("cgrates.org", "s2", "1002"))
	if ids := idx.sessionIDsOfAccount("cgrates.org", "1001"); !reflect.DeepEqual(ids, []string{"s1"}) {
		t.Errorf("unexpected ids: %v", ids)
	}
	if ids := syTestSorted(idx.sessionIDsOfAccount("cgrates.org", "1002")); !reflect.DeepEqual(ids, []string{"s2", "s3"}) {
		t.Errorf("unexpected ids: %v", ids)
	}
	idx.remove("cgrates.org", "s1")
	idx.remove("cgrates.org", "unknown")
	if ids := idx.sessionIDsOfAccount("cgrates.org", "1001"); len(ids) != 0 {
		t.Errorf("unexpected ids: %v", ids)
	}
	if _, has := idx.accounts["cgrates.org:1001"]; has {
		t.Error("empty account entry not removed")
	}
	if rcv := idx.getSession("cgrates.org", "s1"); rcv != nil {
		t.Errorf("session not removed: %s", utils.ToJSON(rcv))
	}
	// same Session-Id within another tenant
	idx.set(syTestSession("other.org", "s3", "1002"))
	if ids := syTestSorted(idx.sessionIDsOfAccount("cgrates.org", "1002")); !reflect.DeepEqual(ids, []string{"s2", "s3"}) {
		t.Errorf("unexpected ids: %v", ids)
	}
}

func TestDiameterAgentSyPolicyStatuses(t *testing.T) {
	s := syTestSession("cgrates.org", "s1", "1001")
	if pcStatuses := syPolicyStatuses(s); len(pcStatuses) != 0 {
		t.Errorf("expected no statuses, received %v", pcStatuses)
	}
	exp := map[string][]string{"credit": {"low"}, "data_quota": {"valid"}}
	sySetPolicyStatuses(s, exp)
	if rcv := syPolicyStatuses(s); !reflect.DeepEqual(exp, rcv) {
		t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv))
	}
}

func TestDiameterAgentSyDisabled(t *testing.T) {
	cfg := config.NewDefaultCGRConfig()
	cfg.DiameterAgentCfg().DictionariesPath = utils.EmptyString
	da, err := NewDiameterAgent(cfg, nil, nil, nil, engine.NewCaps(0, utils.MetaBusy), nil)
	if err != nil {
		t.Fatal(err)
	}
	if da.sy != nil {
		t.Error("Sy should be disabled without request processors setting *opts.*sy")
	}
	var rply string
	if err := da.V1PublishEvent(context.Background(), &utils.CGREvent{}, &rply); err != utils.ErrNotImplemented {
		t.Errorf("expected %v, received %v", utils.ErrNotImplemented, err)
	}
}

func TestDiameterAgentSyNeedsDataManager(t *testing.T) {
	cfg := config.NewDefaultCGRConfig()
	cfg.DiameterAgentCfg().DictionariesPath = utils.EmptyString
	cfg.DiameterAgentCfg().RequestProcessors = []*config.RequestProcessor{
		{ID: "Sy", RequestFields: []*config.FCTemplate{
			{Tag: "SLR", Type: utils.MetaTemplate, Value: utils.NewRSRParsersMustCompile(utils.MetaSLR, utils.InfieldSep)},
		}},
	}
	if _, err := NewDiameterAgent(cfg, nil, nil, nil, engine.NewCaps(0, utils.MetaBusy), nil); !errors.Is(err, utils.ErrNoDatabaseConn) {
		t.Errorf("expected %v, received: %v", utils.ErrNoDatabaseConn, err)
	}
}

// processAccount sends the account summary to ThresholdS, as AccountS does on account changes
func (env *syTestEnv) processAccount(acnt *utils.AccountSummary) error {
	var thIDs []string // thresholds matching the account
	return env.thdS.V1ProcessEvent(context.Background(), acnt.AsCGREvent(nil), &thIDs)
}

func TestDiameterAgentSyParseMessage(t *testing.T) {
	statuses := map[string]string{"credit": "low"} // statuses of the thresholds with higher weight
	if err := syParseMessage("data_quota:valid;credit:normal", statuses); err != nil {
		t.Fatal(err)
	}
	if exp := map[string]string{"credit": "low", "data_quota": "valid"}; !reflect.DeepEqual(exp, statuses) {
		t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(statuses))
	}
	if err := syParseMessage(utils.EmptyString, statuses); err != nil {
		t.Error(err)
	}
	for _, msg := range []string{"data_quota", ":valid", "data_quota:", "credit:low;"} {
		if err := syParseMessage(msg, map[string]string{}); err == nil {
			t.Errorf("expected error for message %q", msg)
		}
	}
}

func TestDiameterAgentSyOperation(t *testing.T) {
	syTestLoadDict(t)
	slr := func(reqType ...int32) *diam.Message { // SLR having the given SL-Request-Type, none if missing
		m := diam.NewRequest(syCmdSpendingLimit, syAppID, dict.Default) // the SLR
		for _, rt := range reqType {
			m.NewAVP(syTestSLRequestTypeAVP, avp.Mbit|avp.Vbit, syTestVendor3GPP, datatype.Enumerated(rt))
		}
		return m
	}
	for _, tc := range []struct {
		name string        // name of the case
		m    *diam.Message // the message
		exp  string        // expected Sy operation
		err  bool          // error expected
	}{
		{name: "InitialSLR", m: slr(0), exp: utils.MetaInitiate},
		{name: "IntermediateSLR", m: slr(1), exp: utils.MetaUpdate},
		{name: "STR", m: diam.NewRequest(diam.SessionTermination, syAppID, dict.Default), exp: utils.MetaTerminate},
		{name: "SNA", m: diam.NewMessage(syCmdSpendingStatusNotification, 0, syAppID, 0, 0, dict.Default)},
		{name: "MissingSLRequestType", m: slr(), err: true},
		{name: "UnsupportedSLRequestType", m: slr(2), err: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op, err := syOperation(tc.m)
			if tc.err != (err != nil) {
				t.Fatalf("expected error: %v, received: %v", tc.err, err)
			}
			if op != tc.exp {
				t.Errorf("expected %q, received %q", tc.exp, op)
			}
		})
	}
}

func TestDiameterAgentIsSyRequest(t *testing.T) {
	for _, tc := range []struct {
		opts utils.MapStorage // options set by the request fields
		exp  bool             // the request is handled as Sy
	}{
		{opts: utils.MapStorage{}},
		{opts: utils.MapStorage{utils.MetaSy: "false"}},
		{opts: utils.MapStorage{utils.MetaSy: "invalid"}},
		{opts: utils.MapStorage{utils.MetaSy: "true"}, exp: true},
		{opts: utils.MapStorage{utils.MetaSy: true}, exp: true},
	} {
		if rcv := isSyRequest(&AgentRequest{Opts: tc.opts}); rcv != tc.exp {
			t.Errorf("expected %v for %s, received %v", tc.exp, utils.ToJSON(tc.opts), rcv)
		}
	}
}

func TestDiameterAgentSyPolicies(t *testing.T) {
	// the policies of the request fields take precedence over the default ones
	opts := map[string]any{
		utils.MetaSyPolicies: utils.MapStorage{
			"data_quota": utils.MapStorage{
				"valid":     []any{"*gt:~*accounts.1001.Balances[DATA].Units:0"},
				"exhausted": []any{"*lte:~*accounts.1001.Balances[DATA].Units:0", "*string:~*req.ID:1001"},
			},
		},
		utils.MetaSyDefaultPolicies: utils.MapStorage{
			"DATA": utils.MapStorage{"EXHAUSTED": []any{"*lte:~*accounts.1001.Balances[DATA].Units:0"}},
		},
	}
	exp := map[string]map[string][]string{
		"data_quota": {
			"valid":     {"*gt:~*accounts.1001.Balances[DATA].Units:0"},
			"exhausted": {"*lte:~*accounts.1001.Balances[DATA].Units:0", "*string:~*req.ID:1001"},
		},
	}
	if rcv, err := syPolicies(opts); err != nil {
		t.Fatal(err)
	} else if !reflect.DeepEqual(exp, rcv) {
		t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv))
	}
	delete(opts, utils.MetaSyPolicies)
	exp = map[string]map[string][]string{"DATA": {"EXHAUSTED": {"*lte:~*accounts.1001.Balances[DATA].Units:0"}}}
	if rcv, err := syPolicies(opts); err != nil {
		t.Fatal(err)
	} else if !reflect.DeepEqual(exp, rcv) {
		t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(rcv))
	}
	if rcv, err := syPolicies(map[string]any{}); err != nil || len(rcv) != 0 {
		t.Errorf("expected no policies, received %v, %v", rcv, err)
	}
	for _, opts := range []map[string]any{
		{utils.MetaSyPolicies: "data_quota"},
		{utils.MetaSyPolicies: utils.MapStorage{"data_quota": "valid"}},
		{utils.MetaSyPolicies: utils.MapStorage{"data_quota": utils.MapStorage{"valid": []any{}}}},
	} {
		if _, err := syPolicies(opts); err == nil {
			t.Errorf("expected error for %s", utils.ToJSON(opts))
		}
	}
}
