// Copyright ITsysCOM GmbH
// SPDX-License-Identifier: AGPL-3.0-or-later

package agents

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cgrates/birpc"
	"github.com/cgrates/cgrates/config"
	"github.com/cgrates/cgrates/engine"
	"github.com/cgrates/cgrates/sessions"
	"github.com/cgrates/cgrates/utils"
	"github.com/cgrates/go-diameter/diam"
	"github.com/cgrates/go-diameter/diam/avp"
	"github.com/cgrates/go-diameter/diam/datatype"
	"github.com/cgrates/go-diameter/diam/dict"
	"github.com/cgrates/go-diameter/diam/sm"
	"github.com/cgrates/go-diameter/diam/sm/smpeer"
)

const (
	all = "ALL"
	raa = "RAA"
	dpa = "DPA"
)

var (
	// errUnknownPolicyCounters is returned when the SLR subscribes to policy counters not known for the account
	errUnknownPolicyCounters = errors.New(utils.UnknownPolicyCounters)
	// errNoAvailablePolicyCounters is returned when no policy counter is available for the account
	errNoAvailablePolicyCounters = errors.New(utils.NoAvailablePolicyCounters)
	// errInvalidSLRequestType is returned when the SL-Request-Type does not match the Sy session state,
	// ie: initial SLR for an existing Sy session
	errInvalidSLRequestType = errors.New(utils.InvalidSLRequestType)
)

// NewDiameterAgent initializes a new DiameterAgent.
// dm is only needed by the *sy request processors (Sy sessions are stored in DataDB) and can be nil otherwise.
func NewDiameterAgent(cgrCfg *config.CGRConfig, cache *engine.CacheS, filterS *engine.FilterS,
	connMgr *engine.ConnManager, caps *engine.Caps, dm *engine.DataManager) (*DiameterAgent, error) {
	da := &DiameterAgent{
		cgrCfg:     cgrCfg,
		cache:      cache,
		fltrS:      filterS,
		connMgr:    connMgr,
		caps:       caps,
		dm:         dm,
		raa:        make(map[string]chan *diam.Message),
		dpa:        make(map[string]chan *diam.Message),
		peers:      make(map[string]diam.Conn),
		dictionary: dict.Default,
	}
	srv, err := birpc.NewServiceWithMethodsRename(da, utils.AgentV1, true, func(oldFn string) (newFn string) {
		return strings.TrimPrefix(oldFn, "V1")
	})
	if err != nil {
		return nil, err
	}
	da.ctx = birpc.WithClient(context.TODO(), srv)
	dictsPath := cgrCfg.DiameterAgentCfg().DictionariesPath
	if len(dictsPath) != 0 {
		if !cgrCfg.DiameterAgentCfg().DictionariesAppendDefaults {
			var err error
			if da.dictionary, err = dict.NewParser(); err != nil {
				return nil, err
			}
		}
		if err := loadDictionaries(da.dictionary, dictsPath, utils.DiameterAgent); err != nil {
			return nil, err
		}
	}
	msgTemplates := da.cgrCfg.TemplatesCfg()
	// Inflate *template field types
	for _, procsr := range da.cgrCfg.DiameterAgentCfg().RequestProcessors {
		if tpls, err := config.InflateTemplates(procsr.RequestFields, msgTemplates); err != nil {
			return nil, err
		} else if tpls != nil {
			procsr.RequestFields = tpls
		}
		if tpls, err := config.InflateTemplates(procsr.ReplyFields, msgTemplates); err != nil {
			return nil, err
		} else if tpls != nil {
			procsr.ReplyFields = tpls
		}
	}
	if da.cgrCfg.DiameterAgentCfg().HasProcessorsWithOpt(utils.MetaSy, msgTemplates) {
		if err := da.restoreSySessions(da.ctx); err != nil {
			return nil, err
		}
	}
	return da, nil
}

// DiameterAgent describes the diameter server
type DiameterAgent struct {
	cgrCfg  *config.CGRConfig
	cache   *engine.CacheS
	fltrS   *engine.FilterS
	connMgr *engine.ConnManager
	caps    *engine.Caps
	dm      *engine.DataManager // stores the Sy sessions
	sy      *syIndex            // lookup index of the Sy sessions, nil without *sy request processors

	raaLck     sync.RWMutex
	raa        map[string]chan *diam.Message
	peersLck   sync.Mutex
	peers      map[string]diam.Conn // peer index by OriginHost;OriginRealm
	dpaLck     sync.RWMutex
	dpa        map[string]chan *diam.Message
	dictionary *dict.Parser // Holds the dictionary to be used by the agent

	ctx context.Context
}

// ListenAndServe is called when DiameterAgent is started, usually from within cmd/cgr-engine
func (da *DiameterAgent) ListenAndServe(stopChan <-chan struct{}) (err error) {
	listeners := da.cgrCfg.DiameterAgentCfg().Listeners
	dSM := da.handlers()
	errChan := make(chan error, len(listeners))
	var activeListeners []net.Listener
	for _, lstnrCfg := range listeners {
		network := utils.FirstNonEmpty(lstnrCfg.Network, utils.TCP)
		addr := utils.FirstNonEmpty(lstnrCfg.Address, ":3868")
		utils.Logger.Info(fmt.Sprintf("<%s> Start listening on <%s>", utils.DiameterAgent, addr))
		lsn, err := diam.MultistreamListen(network, addr)
		if err != nil {
			utils.Logger.Err(fmt.Sprintf("<%s> failed to bind listener %s: %v",
				utils.DiameterAgent, addr, err))
			for _, l := range activeListeners {
				l.Close()
			}
			return err
		}
		activeListeners = append(activeListeners, lsn)
		srv := &diam.Server{
			Network: network,
			Addr:    addr,
			Handler: dSM,
			Dict:    nil,
		}
		go func(s *diam.Server, l net.Listener) {
			errChan <- s.Serve(l)
		}(srv, lsn)
	}

	go da.handleConns(dSM.HandshakeNotify())

	go func() {
		errCh := dSM.ErrorReports()
		for {
			select {
			case e, ok := <-errCh:
				if !ok {
					return
				}
				utils.Logger.Err(fmt.Sprintf("<%s> sm error: %v", utils.DiameterAgent, e))
			case <-stopChan:
				return
			}
		}
	}()

	select {
	case err = <-errChan:
		utils.Logger.Err(fmt.Sprintf("<%s> listener error: %v", utils.DiameterAgent, err))
	case <-stopChan:
		utils.Logger.Info(fmt.Sprintf("<%s> received stop signal", utils.DiameterAgent))
	}

	for _, lsn := range activeListeners {
		lsn.Close()
	}
	return err
}

// Creates the message handlers
func (da *DiameterAgent) handlers() *sm.StateMachine {
	settings := &sm.Settings{
		SupportedApps:    da.cgrCfg.DiameterAgentCfg().CEApplications,
		OriginHost:       datatype.DiameterIdentity(da.cgrCfg.DiameterAgentCfg().OriginHost),
		OriginRealm:      datatype.DiameterIdentity(da.cgrCfg.DiameterAgentCfg().OriginRealm),
		VendorID:         datatype.Unsigned32(da.cgrCfg.DiameterAgentCfg().VendorID),
		ProductName:      datatype.UTF8String(da.cgrCfg.DiameterAgentCfg().ProductName),
		FirmwareRevision: datatype.Unsigned32(utils.DiameterFirmwareRevision),
	}
	var hosts []net.IP
	for _, l := range da.cgrCfg.DiameterAgentCfg().Listeners {
		host, _, splitErr := net.SplitHostPort(l.Address)
		if splitErr != nil {
			host = l.Address
		}
		if host == "" {
			continue
		}
		if ip := net.ParseIP(host); ip != nil {
			hosts = append(hosts, ip)
		}
	}
	if len(hosts) == 0 {
		interfaces, err := net.Interfaces()
		if err != nil {
			utils.Logger.Err(fmt.Sprintf("<%s> error: %v, when querying interfaces for address",
				utils.DiameterAgent, err))
		}
		for _, inter := range interfaces {
			addrs, err := inter.Addrs()
			if err != nil {
				utils.Logger.Err(fmt.Sprintf("<%s> error: %v, when taking address from interface: %s",
					utils.DiameterAgent, err, inter.Name))
				continue
			}
			for _, iAddr := range addrs {
				hosts = append(hosts, net.ParseIP(strings.Split(iAddr.String(), utils.HDRValSep)[0])) // address came in form x.y.z.t/24
			}
		}
	}
	settings.HostIPAddresses = make([]datatype.Address, len(hosts))
	for i, host := range hosts {
		settings.HostIPAddresses[i] = datatype.Address(host)
	}

	dSM := sm.New(settings)
	if da.cgrCfg.DiameterAgentCfg().SyncedConnReqs {
		dSM.HandleFunc(all, da.handleMessage)
		dSM.HandleFunc(raa, da.handleRAA)
		dSM.HandleFunc(dpa, da.handleDPA)
		dSM.HandleFunc(utils.SNA, da.handleSNA)
	} else {
		dSM.HandleFunc(all, func(c diam.Conn, m *diam.Message) { go da.handleMessage(c, m) })
		dSM.HandleFunc(raa, func(c diam.Conn, m *diam.Message) { go da.handleRAA(c, m) })
		dSM.HandleFunc(dpa, func(c diam.Conn, m *diam.Message) { go da.handleDPA(c, m) })
		dSM.HandleFunc(utils.SNA, func(c diam.Conn, m *diam.Message) { go da.handleSNA(c, m) })
	}
	return dSM
}

// handleALL is the handler of all messages coming in via Diameter
func (da *DiameterAgent) handleMessage(c diam.Conn, m *diam.Message) {
	dApp, err := m.Dictionary().App(m.Header.ApplicationID)
	if err != nil {
		utils.Logger.Err(fmt.Sprintf("<%s> decoding app: %d, err: %s",
			utils.DiameterAgent, m.Header.ApplicationID, err.Error()))
		writeOnConn(c, diamErrMsg(m, diam.NoCommonApplication, err.Error()))
		return
	}
	dCmd, err := m.Dictionary().FindCommand(
		m.Header.ApplicationID,
		m.Header.CommandCode)
	if err != nil {
		utils.Logger.Warning(fmt.Sprintf("<%s> decoding app: %d, command %d, err: %s",
			utils.DiameterAgent, m.Header.ApplicationID, m.Header.CommandCode, err.Error()))
		writeOnConn(c, diamErrMsg(m, diam.CommandUnsupported, err.Error()))
		return
	}
	diamDP := newDADataProvider(c, m)
	reqVars := &utils.DataNode{
		Type: utils.NMMapType,
		Map: map[string]*utils.DataNode{
			utils.OriginHost:        utils.NewLeafNode(da.cgrCfg.DiameterAgentCfg().OriginHost), // used in templates
			utils.OriginRealm:       utils.NewLeafNode(da.cgrCfg.DiameterAgentCfg().OriginRealm),
			utils.ProductName:       utils.NewLeafNode(da.cgrCfg.DiameterAgentCfg().ProductName),
			utils.MetaApp:           utils.NewLeafNode(dApp.Name),
			utils.MetaAppID:         utils.NewLeafNode(dApp.ID),
			utils.MetaCmd:           utils.NewLeafNode(dCmd.Short + "R"),
			utils.MetaRemoteAddress: utils.NewLeafNode(c.RemoteAddr().String()),
		},
	}
	if acntID := da.syMessageAccount(m); acntID != utils.EmptyString { // account of the Sy session, for the templates of the messages not carrying it
		reqVars.Map[utils.AccountField] = utils.NewLeafNode(acntID)
	}
	if da.caps.IsLimited() {
		if err := da.caps.Allocate(); err != nil {
			diamErr(c, m, diam.TooBusy, reqVars, da.cgrCfg, da.cache, da.fltrS)
			return
		}
		defer da.caps.Deallocate()
	}

	// cache message for ASR
	if da.cgrCfg.DiameterAgentCfg().ASRTemplate != "" ||
		da.cgrCfg.DiameterAgentCfg().RARTemplate != "" {
		sessID, err := diamDP.FieldAsString([]string{utils.DiamSessionID})
		if err != nil {
			utils.Logger.Warning(
				fmt.Sprintf("<%s> failed retrieving Session-Id err: %s, message: %s",
					utils.DiameterAgent, err.Error(), m))
			diamErr(c, m, diam.UnableToComply, reqVars, da.cgrCfg, da.cache, da.fltrS)
			return
		}
		// cache message data needed for building up the ASR
		if errCh := da.cache.Set(context.TODO(), utils.CacheDiameterMessages, sessID, &diamMsgData{c, m, reqVars},
			nil, true, utils.NonTransactional); errCh != nil {
			utils.Logger.Warning(fmt.Sprintf("<%s> failed message: %s to set Cache: %s", utils.DiameterAgent, m, errCh.Error()))
			diamErr(c, m, diam.UnableToComply, reqVars, da.cgrCfg, da.cache, da.fltrS)
			return
		}
	}

	cgrRplyNM := &utils.DataNode{Type: utils.NMMapType, Map: map[string]*utils.DataNode{}}
	opts := utils.MapStorage{}
	rply := utils.NewOrderedNavigableMap() // share it among different processors
	sessConns, _ := engine.GetConnIDs(da.ctx, da.cgrCfg.DiameterAgentCfg().Conns, utils.MetaSessionS, utils.MetaAny, diamDP, nil, da.fltrS)
	statConns, _ := engine.GetConnIDs(da.ctx, da.cgrCfg.DiameterAgentCfg().Conns, utils.MetaStats, utils.MetaAny, diamDP, nil, da.fltrS)
	thrConns, _ := engine.GetConnIDs(da.ctx, da.cgrCfg.DiameterAgentCfg().Conns, utils.MetaThresholds, utils.MetaAny, diamDP, nil, da.fltrS)
	var processed bool
	var syReq *syRequest // Sy data of the message, set by the Sy request processors
	for _, reqProcessor := range da.cgrCfg.DiameterAgentCfg().RequestProcessors {
		var lclProcessed bool
		agReq := NewAgentRequest(
			diamDP, reqVars, cgrRplyNM, rply, opts,
			reqProcessor.Tenant, da.cgrCfg.GeneralCfg().DefaultTenant,
			utils.FirstNonEmpty(reqProcessor.Timezone,
				da.cgrCfg.GeneralCfg().DefaultTimezone),
			da.cgrCfg, da.cache, da.fltrS, nil) // request built for this processor
		startTime := time.Now()    // moment the processor started
		delete(opts, utils.MetaSy) // *sy is set by the request fields of each processor
		var pass bool              // the processor filters are passing
		if pass, err = da.fltrS.Pass(da.ctx, agReq.Tenant,
			reqProcessor.Filters, agReq); err != nil {
			break
		} else if !pass {
			continue
		}
		if err = agReq.SetFields(reqProcessor.RequestFields); err != nil {
			break
		}
		if isSyRequest(agReq) { // Sy sessions are handled by DiameterAgent, without SessionS
			if syReq, err = da.processSyRequest(reqProcessor, agReq, c, m, false); err == nil {
				lclProcessed = true
			}
		} else {
			lclProcessed, err = processRequestFields(
				da.ctx,
				reqProcessor,
				agReq,
				utils.DiameterAgent, da.connMgr,
				sessConns,
				statConns,
				thrConns,
				startTime)
		}
		if lclProcessed {
			processed = lclProcessed
		}
		if err != nil ||
			lclProcessed && !reqProcessor.Flags.GetBool(utils.MetaContinue) {
			break
		}
	}
	if err != nil {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> error: %s processing message: %s",
				utils.DiameterAgent, err.Error(), m))
		diamErr(c, m, diam.UnableToComply, reqVars, da.cgrCfg, da.cache, da.fltrS)
		return
	}
	if !processed {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> no request processor enabled, ignoring message %s from %s",
				utils.DiameterAgent, m, c.RemoteAddr()))
		diamErr(c, m, diam.UnableToComply, reqVars, da.cgrCfg, da.cache, da.fltrS)
		return
	}
	a, err := diamAnswer(m, 0, false,
		rply, da.cgrCfg.GeneralCfg().DefaultTimezone)
	if err == nil && syReq != nil {
		a, err = da.syAnswer(syReq, m, a)
	}
	if err != nil {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> err: %s, replying to message: %+v",
				utils.DiameterAgent, err.Error(), m))
		diamErr(c, m, diam.UnableToComply, reqVars, da.cgrCfg, da.cache, da.fltrS)
		return
	}
	writeOnConn(c, a)
}

// V1DisconnectSession is part of the sessions.BiRPClient
func (da *DiameterAgent) V1DisconnectSession(ctx context.Context, cgrEv utils.CGREvent, reply *string) error {
	ssID, has := cgrEv.Event[utils.OriginID]
	if !has {
		utils.Logger.Info(
			fmt.Sprintf("<%s> cannot disconnect session, missing OriginID in event: %s",
				utils.DiameterAgent, utils.ToJSON(cgrEv.Event)))
		return utils.ErrMandatoryIeMissing
	}
	originID := ssID.(string)
	switch da.cgrCfg.DiameterAgentCfg().ForcedDisconnect {
	case utils.MetaNone:
		*reply = utils.OK
		return nil
	case utils.MetaASR:
		return da.sendASR(originID, reply)
	case utils.MetaRAR:
		return da.V1AlterSession(ctx, utils.CGREvent{Event: cgrEv.Event}, reply)
	default:
		return fmt.Errorf("Unsupported request type <%s>", da.cgrCfg.DiameterAgentCfg().ForcedDisconnect)
	}
}

// V1SyncSessions is part of the sessions.BiRPCClient interface.
func (da *DiameterAgent) V1SyncSessions(context.Context, string, *[]*sessions.SessionID) error {
	return utils.ErrNotImplemented
}

func (da *DiameterAgent) sendASR(originID string, reply *string) (err error) {
	msg, has := da.cache.Get(utils.CacheDiameterMessages, originID)
	if !has {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> cannot retrieve message from cache with OriginID: <%s>",
				utils.DiameterAgent, originID))
		return utils.ErrMandatoryIeMissing
	}
	dmd := msg.(*diamMsgData)
	aReq := NewAgentRequest(
		newDADataProvider(dmd.c, dmd.m),
		dmd.vars, nil, nil, nil, nil,
		da.cgrCfg.GeneralCfg().DefaultTenant,
		da.cgrCfg.GeneralCfg().DefaultTimezone, da.cgrCfg, da.cache, da.fltrS, nil)
	if err = aReq.SetFields(da.cgrCfg.TemplatesCfg()[da.cgrCfg.DiameterAgentCfg().ASRTemplate]); err != nil {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> cannot disconnect session with OriginID: <%s>, err: %s",
				utils.DiameterAgent, originID, err.Error()))
		return utils.ErrServerError
	}
	m := diam.NewRequest(dmd.m.Header.CommandCode,
		dmd.m.Header.ApplicationID, dmd.m.Dictionary())
	// RFC 6733 section 6.1.9: PXY flag is mandatory for ASR
	m.Header.CommandFlags |= diam.ProxiableFlag
	if err = updateDiamMsgFromNavMap(m, aReq.diamreq,
		da.cgrCfg.GeneralCfg().DefaultTimezone); err != nil {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> cannot disconnect session with OriginID: <%s>, err: %s",
				utils.DiameterAgent, originID, err.Error()))
		return utils.ErrServerError
	}
	if err = writeOnConn(dmd.c, m); err != nil {
		return utils.ErrServerError
	}
	*reply = utils.OK
	return
}

// V1AlterSession sends a rar message to diameter client
func (da *DiameterAgent) V1AlterSession(ctx context.Context, cgrEv utils.CGREvent, reply *string) (err error) {
	originID, err := cgrEv.FieldAsString(utils.OriginID)
	if err != nil {
		return fmt.Errorf("could not retrieve OriginID: %w", err)
	}
	if originID == "" {
		utils.Logger.Info(
			fmt.Sprintf("<%s> cannot send RAR, missing session ID",
				utils.DiameterAgent))
		return utils.ErrMandatoryIeMissing
	}
	msg, has := da.cache.Get(utils.CacheDiameterMessages, originID)
	if !has {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> cannot retrieve message from cache with OriginID: <%s>",
				utils.DiameterAgent, originID))
		return utils.ErrMandatoryIeMissing
	}
	dmd := msg.(*diamMsgData)
	aReq := NewAgentRequest(
		newDADataProvider(dmd.c, dmd.m),
		dmd.vars, nil, nil, nil, nil,
		da.cgrCfg.GeneralCfg().DefaultTenant,
		da.cgrCfg.GeneralCfg().DefaultTimezone, da.cgrCfg, da.cache, da.fltrS, nil)
	if err = aReq.SetFields(da.cgrCfg.TemplatesCfg()[da.cgrCfg.DiameterAgentCfg().RARTemplate]); err != nil {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> cannot send RAR with OriginID: <%s>, err: %s",
				utils.DiameterAgent, originID, err.Error()))
		return utils.ErrServerError
	}
	m := diam.NewRequest(diam.ReAuth,
		dmd.m.Header.ApplicationID, dmd.m.Dictionary())
	// RFC 6733 section 6.1.9: PXY flag is mandatory for ASR
	m.Header.CommandFlags |= diam.ProxiableFlag
	if err = updateDiamMsgFromNavMap(m, aReq.diamreq,
		da.cgrCfg.GeneralCfg().DefaultTimezone); err != nil {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> cannot send RAR with OriginID: <%s>, err: %s",
				utils.DiameterAgent, originID, err.Error()))
		return utils.ErrServerError
	}
	raaCh := make(chan *diam.Message, 1)
	da.raaLck.Lock()
	da.raa[originID] = raaCh
	da.raaLck.Unlock()
	defer func() {
		da.raaLck.Lock()
		delete(da.raa, originID)
		da.raaLck.Unlock()
	}()
	if err = writeOnConn(dmd.c, m); err != nil {
		return utils.ErrServerError
	}
	select {
	case raa := <-raaCh:
		var avps []*diam.AVP
		if avps, err = raa.FindAVPsWithPath([]any{avp.ResultCode}, dict.UndefinedVendorID); err != nil {
			return
		}
		if len(avps) == 0 {
			return fmt.Errorf("Missing AVP")
		}
		var data any
		if data, err = diamAVPAsIface(avps[0]); err != nil {
			return
		} else if data != uint32(diam.Success) {
			return fmt.Errorf("Wrong result code: <%v>", data)
		}
	case <-time.After(time.Second):
		return utils.ErrTimedOut
	}
	*reply = utils.OK
	return
}

// handleRAA is used to handle all Re-Authorize Answers that are received
func (da *DiameterAgent) handleRAA(c diam.Conn, m *diam.Message) {
	avp, err := m.FindAVP(avp.SessionID, dict.UndefinedVendorID)
	if err != nil {
		return
	}
	originID, err := diamAVPAsString(avp)
	if err != nil {
		return
	}
	da.raaLck.Lock()
	ch, has := da.raa[originID]
	da.raaLck.Unlock()
	if !has {
		return
	}
	ch <- m
}

// sendConnStatusReport reports connection status changes to StatS and ThresholdS.
func (da *DiameterAgent) sendConnStatusReport(metadata *smpeer.Metadata, status, localAddr, remoteAddr string) {
	daCfg := da.cgrCfg.DiameterAgentCfg()
	statConns, err := engine.GetConnIDs(da.ctx, daCfg.Conns, utils.MetaStats, utils.MetaAny, utils.MapStorage{}, nil, da.fltrS)
	if err != nil {
		utils.Logger.Err(fmt.Sprintf("failed to process %s conns for %s: %v",
			utils.EventConnectionStatusReport, utils.StatS, err))
		return // nothing to do
	}
	threshConns, err := engine.GetConnIDs(da.ctx, daCfg.Conns, utils.MetaThresholds, utils.MetaAny, utils.MapStorage{}, nil, da.fltrS)
	if err != nil {
		utils.Logger.Err(fmt.Sprintf("failed to process %s conns for %s: %v",
			utils.EventConnectionStatusReport, utils.ThresholdS, err))
		return // nothing to do
	}

	ev := &utils.CGREvent{
		Tenant: da.cgrCfg.GeneralCfg().DefaultTenant,
		ID:     utils.GenUUID(),
		Event: map[string]any{
			utils.ConnLocalAddr:  localAddr,
			utils.ConnRemoteAddr: remoteAddr,
			utils.OriginHost:     metadata.OriginHost,
			utils.OriginRealm:    metadata.OriginRealm,
			utils.ConnStatus:     status,
			utils.Source:         utils.DiameterAgent,
		},
		APIOpts: map[string]any{
			utils.MetaEventType: utils.EventConnectionStatusReport,
		},
	}

	if len(statConns) != 0 {
		ev.APIOpts[utils.OptsStatsProfileIDs] = daCfg.ConnStatusStatQueueIDs
		ev.APIOpts[utils.MetaEventSource] = utils.DiameterAgent
		var reply []string
		if err := da.connMgr.Call(context.TODO(), statConns,
			utils.StatSv1ProcessEvent, ev, &reply); err != nil {
			utils.Logger.Err(fmt.Sprintf("failed to process %s event in %s: %v",
				utils.EventConnectionStatusReport, utils.StatS, err))
		}
		delete(ev.APIOpts, utils.OptsStatsProfileIDs)
	}
	if len(threshConns) != 0 {
		ev.APIOpts[utils.OptsThresholdProfileIDs] = daCfg.ConnStatusThresholdIDs
		ev.APIOpts[utils.MetaEventSource] = utils.DiameterAgent
		var reply []string
		if err := da.connMgr.Call(context.TODO(), threshConns,
			utils.ThresholdSv1ProcessEvent, ev, &reply); err != nil {
			utils.Logger.Err(fmt.Sprintf("failed to process %s event in %s: %v",
				utils.EventConnectionStatusReport, utils.ThresholdS, err))
		}
	}
}

// handleConns handles all connections to the agent and registers them for DPR support.
func (da *DiameterAgent) handleConns(peers <-chan diam.Conn) {
	for c := range peers {
		localAddr, remoteAddr := c.LocalAddr().String(), c.RemoteAddr().String()
		meta, ok := smpeer.FromContext(c.Context())
		if !ok {
			utils.Logger.Warning(fmt.Sprintf(
				"<%s> could not extract peer metadata from connection %s, skipping status tracking",
				utils.DiameterAgent, remoteAddr))
			continue
		}
		da.peersLck.Lock()
		da.peers[remoteAddr] = c
		da.peersLck.Unlock()
		connStatus := utils.ConnStatusUp
		da.sendConnStatusReport(meta, connStatus, localAddr, remoteAddr)
		go func() {
			// Use hybrid approach to detect connection closure. CloseNotify() may not
			// fire if the serve() goroutine is blocked in Read(), so we also perform
			// periodic write checks as a fallback.
			// TODO: Remove fallback once go-diameter fixes CloseNotify race condition.
			defer func() {
				da.peersLck.Lock()
				delete(da.peers, remoteAddr)
				da.peersLck.Unlock()
				da.sendConnStatusReport(meta, utils.ConnStatusDown, localAddr, remoteAddr)
			}()

			closeChan := c.(diam.CloseNotifier).CloseNotify()

			// Setup optional health check ticker. If interval is 0, tickChan remains nil
			// and that select case blocks forever, effectively disabling periodic checks.
			var tickChan <-chan time.Time
			interval := da.cgrCfg.DiameterAgentCfg().ConnHealthCheckInterval
			if interval > 0 {
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				tickChan = ticker.C
			}

			for {
				select {
				case <-closeChan:
					return
				case <-tickChan:
					// Periodic health check: write 0 bytes to detect broken connections.
					if _, err := c.Connection().Write([]byte{}); err != nil {
						return
					}
				}
			}
		}()
	}
}

// handleDPA is used to handle all DisconnectPeer Answers that are received
func (da *DiameterAgent) handleDPA(c diam.Conn, m *diam.Message) {
	remoteAddr := c.RemoteAddr().String()
	da.dpaLck.Lock()
	ch, has := da.dpa[remoteAddr]
	da.dpaLck.Unlock()
	if !has {
		return
	}
	ch <- m
	c.Close()
}

// V1DisconnectPeer sends a DPR message to diameter client.
// Looks up connection by RemoteAddr if provided, otherwise by OriginHost+OriginRealm.
func (da *DiameterAgent) V1DisconnectPeer(ctx context.Context, args *utils.DPRArgs, reply *string) (err error) {
	if args == nil {
		utils.Logger.Info(
			fmt.Sprintf("<%s> cannot send DPR, missing arguments",
				utils.DiameterAgent))
		return utils.ErrMandatoryIeMissing
	}

	if args.DisconnectCause < 0 || args.DisconnectCause > 2 {
		return errors.New("WRONG_DISCONNECT_CAUSE")
	}

	key, conn := da.findPeerConn(args.RemoteAddr, args.OriginHost, args.OriginRealm)
	if conn == nil {
		return utils.ErrNotFound
	}

	// RFC 6733 Section 5.4.1: DPR contains sender's Origin-Host/Realm
	m := diam.NewRequest(diam.DisconnectPeer,
		diam.CHARGING_CONTROL_APP_ID, da.dictionary)
	m.NewAVP(avp.OriginHost, avp.Mbit, 0,
		datatype.DiameterIdentity(da.cgrCfg.DiameterAgentCfg().OriginHost))
	m.NewAVP(avp.OriginRealm, avp.Mbit, 0,
		datatype.DiameterIdentity(da.cgrCfg.DiameterAgentCfg().OriginRealm))
	m.NewAVP(avp.DisconnectCause, avp.Mbit, 0, datatype.Enumerated(args.DisconnectCause))

	dpaCh := make(chan *diam.Message, 1)
	da.dpaLck.Lock()
	da.dpa[key] = dpaCh
	da.dpaLck.Unlock()
	defer func() {
		da.dpaLck.Lock()
		delete(da.dpa, key)
		da.dpaLck.Unlock()
	}()

	if err = writeOnConn(conn, m); err != nil {
		return utils.ErrServerError
	}

	select {
	case dpa := <-dpaCh:
		var avps []*diam.AVP
		if avps, err = dpa.FindAVPsWithPath([]any{avp.ResultCode}, dict.UndefinedVendorID); err != nil {
			return
		}
		if len(avps) == 0 {
			return fmt.Errorf("Missing AVP")
		}
		var data any
		if data, err = diamAVPAsIface(avps[0]); err != nil {
			return
		} else if data != uint32(diam.Success) {
			return fmt.Errorf("Wrong result code: <%v>", data)
		}
	case <-time.After(10 * time.Second):
		return utils.ErrTimedOut
	}
	*reply = utils.OK
	return
}

// V1WarnDisconnect is used to implement the sessions.BiRPClient interface
func (*DiameterAgent) V1WarnDisconnect(context.Context, map[string]any, *string) error {
	return utils.ErrNotImplemented
}

// syIndex holds the Sy sessions in memory, indexed by account. DataDB keeps a copy of
// the sessions, used only to recover them after a restart.
type syIndex struct {
	mu       sync.RWMutex                  // protects sessions and accounts
	sessions map[string]*utils.CGREvent    // [tenant:Session-Id:Origin-Host]Sy session
	accounts map[string]utils.StringSet    // [tenant:account]Session-Id:Origin-Host of the account sessions
	snaLck   sync.Mutex                    // protects sna
	sna      map[string]chan *diam.Message // Session-Id:Origin-Host => channel of the SNR waiting for its SNA
}

// newSyIndex initializes an empty syIndex
func newSyIndex() *syIndex {
	return &syIndex{
		sessions: make(map[string]*utils.CGREvent),
		accounts: make(map[string]utils.StringSet),
		sna:      make(map[string]chan *diam.Message),
	}
}

// get returns a copy of the session with the ID (Session-Id:Origin-Host), nil if not found
func (idx *syIndex) get(tnt, sessID string) (s *utils.CGREvent) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if s = idx.sessions[utils.ConcatenatedKey(tnt, sessID)]; s != nil {
		s = s.Clone()
	}
	return
}

// set adds or replaces the session, moving it to its new account if the account changed.
// The session must not be changed after being set, get returning copies of it.
func (idx *syIndex) set(s *utils.CGREvent) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	sessKey := utils.ConcatenatedKey(s.Tenant, s.ID)         // key of the session
	acntKey := utils.ConcatenatedKey(s.Tenant, syAccount(s)) // key of the account of the session
	if old, has := idx.sessions[sessKey]; has {
		idx.unlinkAccount(utils.ConcatenatedKey(old.Tenant, syAccount(old)), s.ID)
	}
	idx.sessions[sessKey] = s
	if _, has := idx.accounts[acntKey]; !has {
		idx.accounts[acntKey] = make(utils.StringSet)
	}
	idx.accounts[acntKey].Add(s.ID)
}

// remove removes the session with the ID (Session-Id:Origin-Host)
func (idx *syIndex) remove(tnt, sessID string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	sessKey := utils.ConcatenatedKey(tnt, sessID) // key of the session
	if s, has := idx.sessions[sessKey]; has {
		idx.unlinkAccount(utils.ConcatenatedKey(s.Tenant, syAccount(s)), sessID)
		delete(idx.sessions, sessKey)
	}
}

// unlinkAccount removes the session out of the account sessions, must be called with the lock held
func (idx *syIndex) unlinkAccount(acntKey, sessID string) {
	sessIDs, has := idx.accounts[acntKey] // sessions of the account
	if !has {
		return
	}
	sessIDs.Remove(sessID)
	if sessIDs.Size() == 0 {
		delete(idx.accounts, acntKey)
	}
}

// sessionIDs returns the IDs (Session-Id:Origin-Host) of the account sessions
func (idx *syIndex) sessionIDs(tnt, acntID string) []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.accounts[utils.ConcatenatedKey(tnt, acntID)].AsSlice()
}

// sySessionID returns the ID of the Sy session the message belongs to: the Session-Id,
// set by the request fields as *originID, and the Origin-Host of the message concatenated
func sySessionID(cgrEv *utils.CGREvent, m *diam.Message) (sessID string, err error) {
	originID := utils.IfaceAsString(cgrEv.APIOpts[utils.MetaOriginID]) // Session-Id of the message
	if originID == utils.EmptyString {
		return utils.EmptyString, utils.NewErrMandatoryIeMissing(utils.MetaOriginID)
	}
	originHost := syAVPAsString(m, avp.OriginHost) // Origin-Host of the message, the PCRF
	if originHost == utils.EmptyString {
		return utils.EmptyString, utils.NewErrMandatoryIeMissing(utils.OriginHost)
	}
	return utils.ConcatenatedKey(originID, originHost), nil
}

// syMessageAccount returns the account of the Sy session the message belongs to, empty if the session is not known
func (da *DiameterAgent) syMessageAccount(m *diam.Message) string {
	if da.sy == nil || m.Header.ApplicationID != utils.SyAppID {
		return utils.EmptyString
	}
	s := da.sy.get(da.cgrCfg.GeneralCfg().DefaultTenant, utils.ConcatenatedKey(
		syAVPAsString(m, avp.SessionID), syAVPAsString(m, avp.OriginHost))) // session of the message
	if s == nil {
		return utils.EmptyString
	}
	return syAccount(s)
}

// syAccount returns the account the Sy session is attached to
func syAccount(s *utils.CGREvent) string {
	return utils.IfaceAsString(s.Event[utils.AccountField])
}

// syStatuses returns the subscribed policy counters of the Sy session with their last reported statuses
func syStatuses(s *utils.CGREvent) (statuses map[string]string, err error) {
	statuses = make(map[string]string)
	err = syParseMessage(utils.IfaceAsString(s.APIOpts[utils.MetaPolicyCounters]), statuses)
	return
}

// sySetStatuses stores the subscribed policy counters with their statuses within the Sy session,
// in the format of the threshold message, so the session is stored the same way by every DataDB
func sySetStatuses(s *utils.CGREvent, statuses map[string]string) {
	pcStatuses := make([]string, 0, len(statuses)) // <Policy-Counter-Identifier>:<Policy-Counter-Status> pairs
	for pcID, status := range statuses {
		pcStatuses = append(pcStatuses, pcID+utils.InInFieldSep+status)
	}
	s.APIOpts[utils.MetaPolicyCounters] = strings.Join(pcStatuses, utils.InfieldSep)
}

// syLockKey returns the ID used to lock the Sy session with guardian
func syLockKey(tnt, sessID string) string {
	return utils.ConcatenatedKey(utils.MetaAgentSessions, tnt, sessID)
}

// restoreSySessions recovers the Sy sessions out of DataDB, only when there are *sy request processors configured.
func (da *DiameterAgent) restoreSySessions(ctx context.Context) (err error) {
	var sySess []*utils.CGREvent // sessions stored before the restart
	if sySess, err = da.dm.GetAgentSessions(ctx); err != nil && err != utils.ErrNotFound {
		return
	}
	da.sy = newSyIndex()
	for _, s := range sySess {
		da.sy.set(s)
	}
	if len(sySess) != 0 {
		utils.Logger.Info(fmt.Sprintf("<%s> recovered %d Sy sessions out of DataDB",
			utils.DiameterAgent, len(sySess)))
	}
	return nil
}

// syRequest holds the Sy data of a message processed by a *sy request processor
type syRequest struct {
	reqProcessor *config.RequestProcessor       // processor which handled the message
	agReq        *AgentRequest                  // request the reply was built out of
	session      *utils.CGREvent                // session created or updated by the message, nil otherwise
	pcIDs        []string                       // Policy-Counter-Identifiers requested by the message, empty for all
	policies     map[string]map[string][]string // [Policy-Counter-Identifier][Policy-Counter-Status]filters set by the request fields
}

// isSyRequest returns true if the request fields of the processor set *opts.*sy to true
func isSyRequest(agReq *AgentRequest) (isSy bool) {
	isSy, _ = utils.IfaceAsBool(agReq.Opts[utils.MetaSy])
	return
}

// processSyRequest processes the message with a Sy request processor, after its filters passed
// and its request fields were set. The Sy session is handled based on the message itself
// (initial SLR, intermediate SLR or STR), the processor being selected by its filters. When
// building the SNR the message is the initial SLR of the session and no Sy operation is done.
// The policy counters with their statuses are described by the request fields under *opts.*syPolicies,
// a threshold being created for every status of the subscribed policy counters when answering the SLR.
// The reply fields find the error of the Sy operation under *cgrep.Error.
func (da *DiameterAgent) processSyRequest(reqProcessor *config.RequestProcessor,
	agReq *AgentRequest, c diam.Conn, m *diam.Message, buildSNR bool) (syReq *syRequest, err error) {
	cgrEv := utils.NMAsCGREvent(agReq.CGRRequest, agReq.Tenant, utils.NestingSep, agReq.Opts) // event built by the request fields
	if cgrEv == nil {                                                                         // no request fields populated
		cgrEv = &utils.CGREvent{Tenant: agReq.Tenant, Event: make(map[string]any), APIOpts: agReq.Opts}
	}
	if reqProcessor.Flags.Has(utils.MetaLog) {
		utils.Logger.Info(
			fmt.Sprintf("<%s> LOG, processorID: <%s>, diameter request: %s",
				utils.DiameterAgent, reqProcessor.ID, agReq.Request.String()))
		utils.Logger.Info(
			fmt.Sprintf("<%s> LOG, processorID: <%s>, CGREvent: %s",
				utils.DiameterAgent, reqProcessor.ID, utils.ToIJSON(cgrEv)))
	}
	syReq = &syRequest{reqProcessor: reqProcessor, agReq: agReq}
	var syErr error // error of the Sy operation, passed to the reply fields
	var syOp string // Sy operation requested by the message
	if !buildSNR {
		syOp, syErr = syOperation(m)
	}
	switch syOp {
	case utils.MetaInitiate:
		syReq.session, syErr = da.syInitiate(cgrEv, c, m)
	case utils.MetaUpdate:
		syReq.session, syErr = da.syUpdate(cgrEv, m)
	case utils.MetaTerminate:
		syErr = da.syTerminate(cgrEv, m)
	}
	if syErr == nil && syReq.session != nil {
		syReq.pcIDs, syErr = syPolicyCounterIDs(m)
	}
	if syErr == nil && syReq.session != nil {
		syReq.policies, syErr = syPolicies(cgrEv.APIOpts)
	}
	if syErr != nil {
		syReq.session = nil // nothing to store
		if syErr != utils.ErrSessionNotFound {
			utils.Logger.Warning(
				fmt.Sprintf("<%s> processorID: <%s>, Sy error: %s, processing message: %s",
					utils.DiameterAgent, reqProcessor.ID, syErr.Error(), m))
		}
	}
	agReq.setCGRReply(nil, syErr)
	if err = agReq.SetFields(reqProcessor.ReplyFields); err != nil {
		return nil, err
	}
	if reqProcessor.Flags.Has(utils.MetaLog) {
		utils.Logger.Info(
			fmt.Sprintf("<%s> LOG, processorID: <%s>, diameter reply: %s",
				utils.DiameterAgent, reqProcessor.ID, agReq.Reply))
	}
	return
}

// syOperation returns the Sy operation requested by the message: *initiate for the initial SLR,
// *update for the intermediate SLR and *terminate for the STR, empty for any other message
func syOperation(m *diam.Message) (op string, err error) {
	switch m.Header.CommandCode {
	case diam.SessionTermination:
		return utils.MetaTerminate, nil
	case utils.SyCmdSpendingLimit:
	default:
		return
	}
	var rtAVPs []*diam.AVP // SL-Request-Type AVPs within the SLR
	if rtAVPs, err = m.FindAVPsWithPath([]any{utils.SLRequestType},
		dict.UndefinedVendorID); err != nil {
		return
	}
	if len(rtAVPs) == 0 {
		return utils.EmptyString, utils.NewErrMandatoryIeMissing(utils.SLRequestType)
	}
	var rt string // SL-Request-Type of the SLR
	if rt, err = diamAVPAsString(rtAVPs[0]); err != nil {
		return
	}
	switch rt {
	case utils.SyInitialRequest:
		return utils.MetaInitiate, nil
	case utils.SyIntermediateRequest:
		return utils.MetaUpdate, nil
	}
	return utils.EmptyString, fmt.Errorf("unsupported %s: <%s>", utils.SLRequestType, rt)
}

// syInitiate builds a new Sy session out of the event and the initial SLR.
// The session is a CGREvent having the Session-Id and the Origin-Host of the SLR concatenated as ID,
// the fields set by the request fields (*cgreq) as Event and the data used internally
// (*originID as the Session-Id, peer, policy counter statuses) as APIOpts.
func (da *DiameterAgent) syInitiate(cgrEv *utils.CGREvent, c diam.Conn,
	m *diam.Message) (s *utils.CGREvent, err error) {
	var sessID string // Session-Id:Origin-Host of the SLR
	if sessID, err = sySessionID(cgrEv, m); err != nil {
		return
	}
	if da.sy.get(cgrEv.Tenant, sessID) != nil { // TS 29.219 4.5.1.3: the SLR of an existing Sy session must be an intermediate one
		return nil, errInvalidSLRequestType
	}
	s = &utils.CGREvent{
		Tenant:  cgrEv.Tenant,
		ID:      sessID,
		Event:   maps.Clone(cgrEv.Event),
		APIOpts: map[string]any{utils.MetaOriginID: cgrEv.APIOpts[utils.MetaOriginID]},
	}
	if syAccount(s) == utils.EmptyString {
		return nil, utils.NewErrMandatoryIeMissing(utils.AccountField)
	}
	if c != nil {
		if meta, has := smpeer.FromContext(c.Context()); has { // the peer (PCRF or DRA) the SLR came through
			s.APIOpts[utils.MetaRemoteAddress] = c.RemoteAddr().String()
			s.APIOpts[utils.MetaRemoteHost] = string(meta.OriginHost)
			s.APIOpts[utils.MetaRemoteRealm] = string(meta.OriginRealm)
		}
	}
	return
}

// syUpdate retrieves the Sy session of the intermediate SLR
func (da *DiameterAgent) syUpdate(cgrEv *utils.CGREvent, m *diam.Message) (s *utils.CGREvent, err error) {
	var sessID string // Session-Id:Origin-Host of the SLR
	if sessID, err = sySessionID(cgrEv, m); err != nil {
		return
	}
	if s = da.sy.get(cgrEv.Tenant, sessID); s == nil {
		return nil, utils.ErrSessionNotFound
	}
	return
}

// syTerminate removes the Sy session of the STR
func (da *DiameterAgent) syTerminate(cgrEv *utils.CGREvent, m *diam.Message) (err error) {
	var sessID string // Session-Id:Origin-Host of the STR
	if sessID, err = sySessionID(cgrEv, m); err != nil {
		return
	}
	defer da.dm.Lock(syLockKey(cgrEv.Tenant, sessID))()
	s := da.sy.get(cgrEv.Tenant, sessID) // session to be removed
	if s == nil {
		return utils.ErrSessionNotFound
	}
	return da.removeAgentSession(s)
}

// removeAgentSession removes the thresholds of the Sy session and the session itself out of DataDB
// and out of memory, must be called with the session locked
func (da *DiameterAgent) removeAgentSession(s *utils.CGREvent) (err error) {
	if err = da.syRemoveThresholds(s.Tenant,
		syThresholdIDs(s.ID, syPolicyStatuses(s))); err != nil { // the session is removed anyway, its thresholds having nothing to notify anymore
		utils.Logger.Warning(
			fmt.Sprintf("<%s> failed removing the thresholds of Sy session <%s>, err: %s",
				utils.DiameterAgent, utils.ConcatenatedKey(s.Tenant, s.ID), err.Error()))
	}
	if err = da.dm.RemoveAgentSession(da.ctx, s.Tenant, s.ID); err != nil &&
		err != utils.ErrNotFound { // ErrNotFound: removed in the meantime
		return
	}
	da.sy.remove(s.Tenant, s.ID)
	return nil
}

// storeAgentSession stores the Sy session into DataDB, for recovery, and into memory,
// must be called with the session locked
func (da *DiameterAgent) storeAgentSession(s *utils.CGREvent) (err error) {
	if err = da.dm.SetAgentSession(da.ctx, s); err != nil {
		return
	}
	da.sy.set(s)
	return
}

// syPolicies returns the policies set by the request fields under *opts.*syPolicies.<Policy-Counter-Identifier>.<Policy-Counter-Status>:
// the filters of the threshold triggered when the account enters the status. The filters of a status
// are set by *group fields having the same path, one filter per field. When no *syPolicies are set, the
// *syDefaultPolicies (set by the default *slr template) are used.
func syPolicies(opts map[string]any) (policies map[string]map[string][]string, err error) {
	policies = make(map[string]map[string][]string)
	optName := utils.MetaSyPolicies // option holding the policies
	pcsIface, has := opts[optName]  // policy counters set by the request fields
	if !has {
		optName = utils.MetaSyDefaultPolicies
		if pcsIface, has = opts[optName]; !has {
			return
		}
	}
	pcs, canCast := syAsMap(pcsIface) // [Policy-Counter-Identifier]statuses
	if !canCast {
		return nil, fmt.Errorf("cannot cast %s: <%T> to a map", optName, pcsIface)
	}
	for pcID, statusesIface := range pcs {
		statuses, canCast := syAsMap(statusesIface) // [Policy-Counter-Status]filters
		if !canCast {
			return nil, fmt.Errorf("cannot cast the statuses of policy counter <%s>: <%T> to a map",
				pcID, statusesIface)
		}
		policies[pcID] = make(map[string][]string, len(statuses))
		for status, fltrsIface := range statuses {
			var fltrs []string // filters of the threshold of the status
			if fltrs, err = utils.IfaceAsStringSlice(fltrsIface); err != nil {
				return nil, err
			}
			if len(fltrs) == 0 {
				return nil, fmt.Errorf("no filters for status <%s> of policy counter <%s>", status, pcID)
			}
			policies[pcID][status] = fltrs
		}
	}
	return
}

// syAsMap returns the value as map, the request fields building the maps within *opts as MapStorage
func syAsMap(val any) (mp map[string]any, canCast bool) {
	switch v := val.(type) {
	case utils.MapStorage:
		return v, true
	case map[string]any:
		return v, true
	}
	return
}

// syThresholdID returns the ID of the threshold of the policy counter status within the Sy session
func syThresholdID(sessID, pcID, status string) string {
	return utils.ConcatenatedKey(utils.MetaSy, sessID, pcID, status)
}

// syThresholdIDs returns the IDs of the thresholds of the policy counter statuses within the Sy session
func syThresholdIDs(sessID string, pcStatuses map[string][]string) (thIDs []string) {
	for pcID, statuses := range pcStatuses {
		for _, status := range statuses {
			thIDs = append(thIDs, syThresholdID(sessID, pcID, status))
		}
	}
	return
}

// syPolicyStatuses returns the statuses of the subscribed policy counters of the Sy session, each having a threshold
func syPolicyStatuses(s *utils.CGREvent) (pcStatuses map[string][]string) {
	pcStatuses = make(map[string][]string)
	pcStatusesStr := utils.IfaceAsString(s.APIOpts[utils.MetaPolicyStatuses]) // <Policy-Counter-Identifier>:<Policy-Counter-Status> pairs
	if pcStatusesStr == utils.EmptyString {
		return
	}
	for pcStatus := range strings.SplitSeq(pcStatusesStr, utils.InfieldSep) {
		if pcID, status, has := strings.Cut(pcStatus, utils.InInFieldSep); has {
			pcStatuses[pcID] = append(pcStatuses[pcID], status)
		}
	}
	return
}

// sySetPolicyStatuses stores the statuses of the subscribed policy counters within the Sy session,
// in the format of the threshold message, so the session is stored the same way by every DataDB
func sySetPolicyStatuses(s *utils.CGREvent, pcStatuses map[string][]string) {
	var pairs []string // <Policy-Counter-Identifier>:<Policy-Counter-Status> pairs
	for pcID, statuses := range pcStatuses {
		for _, status := range statuses {
			pairs = append(pairs, pcID+utils.InInFieldSep+status)
		}
	}
	s.APIOpts[utils.MetaPolicyStatuses] = strings.Join(pairs, utils.InfieldSep)
}

// syConnIDs returns the connections of DiameterAgent towards the subsystem, needed by the Sy request processors
func (da *DiameterAgent) syConnIDs(connType, tnt string) (conns []string, err error) {
	if conns, err = engine.GetConnIDs(da.ctx, da.cgrCfg.DiameterAgentCfg().Conns,
		connType, tnt, utils.MapStorage{}, nil, da.fltrS); err != nil {
		return
	}
	if len(conns) == 0 {
		return nil, fmt.Errorf("Sy request processors without %s connections", connType)
	}
	return
}

// sySetThresholds creates via AdminS the thresholds of the statuses of the subscribed policy counters,
// replacing the ones of the previous subscription, and returns the statuses having a threshold together with
// the current statuses. Every threshold triggers the *publishEvent action once (MaxHits 1), the thresholds of
// the current statuses being triggered here already, so the account triggers a threshold only when moving
// into another status. The thresholds of the other statuses of the policy counter are reset by syPublish
// once the status changed. The actions are executed asynchronously since they need the session, locked
// while answering the SLR. Must be called with the session locked.
func (da *DiameterAgent) sySetThresholds(s *utils.CGREvent, subscribed []string,
	policies map[string]map[string][]string) (pcStatuses map[string][]string,
	statuses map[string]string, err error) {
	var admConns, thdConns []string // connections towards AdminS and ThresholdS
	if admConns, err = da.syConnIDs(utils.MetaAdminS, s.Tenant); err != nil {
		return
	}
	if thdConns, err = da.syConnIDs(utils.MetaThresholds, s.Tenant); err != nil {
		return
	}
	oldThIDs := utils.NewStringSet(syThresholdIDs(s.ID, syPolicyStatuses(s))) // thresholds of the previous subscription
	acntID := syAccount(s)                                                    // account monitored by the thresholds
	acntFltrs := []string{
		utils.ConcatenatedKey(utils.MetaString,
			utils.DynamicDataPrefix+utils.MetaReq+utils.NestingSep+utils.ID, acntID),
		utils.ConcatenatedKey(utils.MetaString,
			utils.DynamicDataPrefix+utils.MetaOpts+utils.NestingSep+utils.MetaEventType, utils.MetaAccount),
	} // filters matching the account events sent by AccountS
	pcStatuses = make(map[string][]string, len(subscribed))
	thPcStatus := make(map[string][2]string) // [threshold ID]policy counter and status of the threshold
	thIDs := make([]string, 0, len(subscribed))
	defer func() {
		if err == nil {
			return
		}
		var newThIDs []string // thresholds created here, removed on failure
		for _, thID := range thIDs {
			if !oldThIDs.Has(thID) {
				newThIDs = append(newThIDs, thID)
			}
		}
		if errRm := da.syRemoveThresholds(s.Tenant, newThIDs); errRm != nil {
			utils.Logger.Warning(
				fmt.Sprintf("<%s> failed removing the thresholds of Sy session <%s>, err: %s",
					utils.DiameterAgent, utils.ConcatenatedKey(s.Tenant, s.ID), errRm.Error()))
		}
	}()
	for _, pcID := range subscribed {
		for status, fltrs := range policies[pcID] {
			thID := syThresholdID(s.ID, pcID, status) // threshold of the status
			var rply string
			if err = da.connMgr.Call(da.ctx, admConns, utils.AdminSv1SetThresholdProfile,
				&utils.ThresholdProfileWithAPIOpts{
					ThresholdProfile: &utils.ThresholdProfile{
						Tenant:           s.Tenant,
						ID:               thID,
						FilterIDs:        append(slices.Clone(acntFltrs), fltrs...),
						MaxHits:          1,
						ActionProfileIDs: []string{utils.MetaPublishEvent},
						Async:            true,
						Message:          pcID + utils.InInFieldSep + status,
					},
					APIOpts: map[string]any{utils.MetaEventSource: utils.DiameterAgent},
				}, &rply); err != nil {
				return
			}
			thIDs = append(thIDs, thID)
			pcStatuses[pcID] = append(pcStatuses[pcID], status)
			thPcStatus[thID] = [2]string{pcID, status}
		}
	}
	var keptThIDs []string // thresholds of the previous subscription which are kept, reset to start over
	for _, thID := range thIDs {
		if oldThIDs.Has(thID) {
			keptThIDs = append(keptThIDs, thID)
		}
	}
	if err = da.syResetThresholds(s.Tenant, keptThIDs); err != nil {
		return
	}
	statuses = make(map[string]string, len(subscribed))
	if len(thIDs) != 0 {
		var matched []string // thresholds of the current statuses, triggered by the account event
		if err = da.connMgr.Call(da.ctx, thdConns, utils.ThresholdSv1ProcessEvent,
			&utils.CGREvent{
				Tenant: s.Tenant,
				ID:     utils.UUIDSha1Prefix(),
				Event:  map[string]any{utils.ID: acntID},
				APIOpts: map[string]any{
					utils.MetaEventSource:         utils.DiameterAgent,
					utils.MetaEventType:           utils.MetaAccount,
					utils.OptsThresholdProfileIDs: thIDs,
				},
			}, &matched); err != nil {
			if err.Error() != utils.ErrNotFound.Error() {
				return
			}
			err = nil // the account is in none of the statuses
		}
		for _, thID := range matched {
			if pcStatus, has := thPcStatus[thID]; has {
				statuses[pcStatus[0]] = pcStatus[1]
			}
		}
	}
	var oldOnlyThIDs []string // thresholds of the previous subscription only
	for thID := range oldThIDs {
		if _, has := thPcStatus[thID]; !has {
			oldOnlyThIDs = append(oldOnlyThIDs, thID)
		}
	}
	if errRm := da.syRemoveThresholds(s.Tenant, oldOnlyThIDs); errRm != nil { // the new subscription is set already
		utils.Logger.Warning(
			fmt.Sprintf("<%s> failed removing the previous thresholds of Sy session <%s>, err: %s",
				utils.DiameterAgent, utils.ConcatenatedKey(s.Tenant, s.ID), errRm.Error()))
	}
	return
}

// syRemoveThresholds removes the thresholds via AdminS, ignoring the ones removed in the meantime
func (da *DiameterAgent) syRemoveThresholds(tnt string, thIDs []string) (err error) {
	if len(thIDs) == 0 {
		return
	}
	var admConns []string // connections towards AdminS
	if admConns, err = da.syConnIDs(utils.MetaAdminS, tnt); err != nil {
		return
	}
	for _, thID := range thIDs {
		var rply string
		if errRm := da.connMgr.Call(da.ctx, admConns, utils.AdminSv1RemoveThresholdProfile,
			&utils.TenantIDWithAPIOpts{
				TenantID: &utils.TenantID{Tenant: tnt, ID: thID},
				APIOpts:  map[string]any{utils.MetaEventSource: utils.DiameterAgent},
			}, &rply); errRm != nil && errRm.Error() != utils.ErrNotFound.Error() {
			err = errors.Join(err, errRm)
		}
	}
	return
}

// syResetThresholds resets the hits of the thresholds so they can be triggered again, ignoring the ones removed in the meantime
func (da *DiameterAgent) syResetThresholds(tnt string, thIDs []string) (err error) {
	if len(thIDs) == 0 {
		return
	}
	var thdConns []string // connections towards ThresholdS
	if thdConns, err = da.syConnIDs(utils.MetaThresholds, tnt); err != nil {
		return
	}
	for _, thID := range thIDs {
		var rply string
		if errRst := da.connMgr.Call(da.ctx, thdConns, utils.ThresholdSv1ResetThreshold,
			&utils.TenantIDWithAPIOpts{
				TenantID: &utils.TenantID{Tenant: tnt, ID: thID},
				APIOpts:  map[string]any{utils.MetaEventSource: utils.DiameterAgent},
			}, &rply); errRst != nil && errRst.Error() != utils.ErrNotFound.Error() {
			err = errors.Join(err, errRst)
		}
	}
	return
}

// syParseMessage adds to the statuses the ones within the threshold message, having
// the format: <Policy-Counter-Identifier>:<Policy-Counter-Status>[;<Policy-Counter-Identifier>:<Policy-Counter-Status>].
// The first status of a policy counter is kept, the thresholds being sorted by weight.
func syParseMessage(msg string, statuses map[string]string) (err error) {
	if msg == utils.EmptyString {
		return
	}
	for pcStatus := range strings.SplitSeq(msg, utils.InfieldSep) {
		pcID, status, has := strings.Cut(pcStatus, utils.InInFieldSep) // policy counter and its status
		if !has || pcID == utils.EmptyString || status == utils.EmptyString {
			return fmt.Errorf("invalid policy counter status: <%s> in message: <%s>", pcStatus, msg)
		}
		if _, has := statuses[pcID]; !has {
			statuses[pcID] = status
		}
	}
	return
}

// syAddReports adds the Policy-Counter-Status-Report AVPs of the statuses to the message
func syAddReports(m *diam.Message, statuses map[string]string) (err error) {
	var rptAVP, pcIDAVP, statusAVP *dict.AVP // dictionary definitions of the report AVPs
	if rptAVP, err = m.Dictionary().FindAVP(m.Header.ApplicationID, utils.PolicyCounterStatusReport); err != nil {
		return
	}
	if pcIDAVP, err = m.Dictionary().FindAVP(m.Header.ApplicationID, utils.PolicyCounterIdentifier); err != nil {
		return
	}
	if statusAVP, err = m.Dictionary().FindAVP(m.Header.ApplicationID, utils.PolicyCounterStatus); err != nil {
		return
	}
	for pcID, status := range statuses {
		m.NewAVP(rptAVP.Code, avp.Mbit|avp.Vbit, rptAVP.VendorID, &diam.GroupedAVP{AVP: []*diam.AVP{
			diam.NewAVP(pcIDAVP.Code, avp.Mbit|avp.Vbit, pcIDAVP.VendorID, datatype.UTF8String(pcID)),
			diam.NewAVP(statusAVP.Code, avp.Mbit|avp.Vbit, statusAVP.VendorID, datatype.UTF8String(status)),
		}})
	}
	return
}

// syPolicyCounterIDs returns the Policy-Counter-Identifiers requested within the message, without duplicates
func syPolicyCounterIDs(m *diam.Message) (pcIDs []string, err error) {
	var pcAVPs []*diam.AVP // Policy-Counter-Identifier AVPs within the message
	if pcAVPs, err = m.FindAVPsWithPath([]any{utils.PolicyCounterIdentifier},
		dict.UndefinedVendorID); err != nil {
		return
	}
	for _, pcAVP := range pcAVPs {
		var pcID string // requested Policy-Counter-Identifier
		if pcID, err = diamAVPAsString(pcAVP); err != nil {
			return
		}
		if !slices.Contains(pcIDs, pcID) {
			pcIDs = append(pcIDs, pcID)
		}
	}
	return
}

// syAnswer applies the Sy subscription rules on the answer built by the *sy request processor:
// the PCRF subscribes to the requested policy counters (all the available ones if none was requested),
// the available ones being described by the request fields. The thresholds of the statuses of the
// subscribed policy counters are set, the reports of their current statuses are added to the answer
// and the session is stored with them. If a requested policy counter is unknown, there is no policy
// counter available or the thresholds cannot be set, the reply fields are processed again having the
// error within *cgrep.Error so the templates can build the error answer, the session staying as it was.
func (da *DiameterAgent) syAnswer(syReq *syRequest, m, a *diam.Message) (_ *diam.Message, err error) {
	if syReq.session == nil { // nothing to subscribe
		return a, nil
	}
	subscribed := syReq.pcIDs // Policy-Counter-Identifiers the PCRF subscribes to
	if len(subscribed) == 0 {
		if len(syReq.policies) == 0 {
			return da.syErrorAnswer(syReq, m, errNoAvailablePolicyCounters)
		}
		subscribed = slices.Collect(maps.Keys(syReq.policies))
	}
	for _, pcID := range subscribed {
		if _, has := syReq.policies[pcID]; !has {
			return da.syErrorAnswer(syReq, m, errUnknownPolicyCounters)
		}
	}
	s := syReq.session // session subscribing
	defer da.dm.Lock(syLockKey(s.Tenant, s.ID))()
	pcStatuses, statuses, syErr := da.sySetThresholds(s, subscribed, syReq.policies)
	if syErr != nil {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> processorID: <%s>, failed setting the thresholds of Sy session <%s>, err: %s",
				utils.DiameterAgent, syReq.reqProcessor.ID, utils.ConcatenatedKey(s.Tenant, s.ID), syErr.Error()))
		return da.syErrorAnswer(syReq, m, syErr)
	}
	sySetPolicyStatuses(s, pcStatuses)
	sySetStatuses(s, statuses)
	if err = syAddReports(a, statuses); err != nil {
		return
	}
	if err = da.storeAgentSession(s); err != nil {
		return
	}
	return a, nil
}

// syErrorAnswer builds the answer of the Sy error, processing the reply fields again having the error within *cgrep.Error
func (da *DiameterAgent) syErrorAnswer(syReq *syRequest, m *diam.Message, syErr error) (_ *diam.Message, err error) {
	syReq.agReq.Reply.RemoveAll()
	syReq.agReq.setCGRReply(nil, syErr)
	if err = syReq.agReq.SetFields(syReq.reqProcessor.ReplyFields); err != nil {
		return
	}
	return diamAnswer(m, 0, false, syReq.agReq.Reply,
		da.cgrCfg.GeneralCfg().DefaultTimezone)
}

// V1PublishEvent informs DiameterAgent about the change of an account, called by ThresholdS via the
// *publishEvent action. The *thresholdMessage option holds the policy counter statuses of the triggered
// threshold and *thresholdID its ID. A threshold created for a Sy session notifies only that session, any
// other threshold notifying every Sy session of the account. The SNR is built by the *sy request processors
// and sent to the PCRF when the status of a subscribed policy counter changed.
func (da *DiameterAgent) V1PublishEvent(ctx context.Context, cgrEv *utils.CGREvent, reply *string) (err error) {
	if da.sy == nil {
		return utils.ErrNotImplemented
	}
	if cgrEv == nil || cgrEv.Event == nil {
		return utils.NewErrMandatoryIeMissing(utils.Event)
	}
	acntID := utils.IfaceAsString(cgrEv.Event[utils.ID]) // ID of the changed account
	if acntID == utils.EmptyString {
		return utils.NewErrMandatoryIeMissing(utils.ID)
	}
	statuses := make(map[string]string) // statuses within the message of the triggered threshold
	if err = syParseMessage(utils.IfaceAsString(cgrEv.APIOpts[utils.OptsThresholdMessage]), statuses); err != nil {
		return
	}
	thID := utils.IfaceAsString(cgrEv.APIOpts[utils.OptsThresholdID])              // threshold which triggered the event
	tnt := utils.FirstNonEmpty(cgrEv.Tenant, da.cgrCfg.GeneralCfg().DefaultTenant) // tenant of the account
	sessIDs := da.sy.sessionIDs(tnt, acntID)                                       // Sy sessions of the account
	if len(statuses) == 0 || len(sessIDs) == 0 {                                   // nothing to notify
		*reply = utils.OK
		return
	}
	var withErrs bool // at least one session failed to be notified
	for _, sessID := range sessIDs {
		if err := da.syPublish(ctx, tnt, sessID, thID, statuses); err != nil {
			utils.Logger.Warning(
				fmt.Sprintf("<%s> failed notifying Sy session <%s> of account <%s>, err: %s",
					utils.DiameterAgent, sessID, utils.ConcatenatedKey(tnt, acntID), err.Error()))
			withErrs = true
		}
	}
	if withErrs {
		return utils.ErrPartiallyExecuted
	}
	*reply = utils.OK
	return
}

// syPublish sends the SNR of the Sy session if the status of its subscribed policy counters changed.
// When the event was triggered by a threshold of the session, the thresholds of the other statuses of
// the policy counter are reset once the change is sent, so they trigger again when the account moves
// into their status, while the threshold itself is reset if the change could not be sent, so it is
// sent again on the next account change.
func (da *DiameterAgent) syPublish(ctx context.Context, tnt, sessID, thID string,
	statuses map[string]string) (err error) {
	defer da.dm.Lock(syLockKey(tnt, sessID))()
	s := da.sy.get(tnt, sessID) // copy of the session to be notified
	if s == nil {               // removed in the meantime
		return
	}
	pcStatuses := syPolicyStatuses(s)                                   // statuses of the subscribed policy counters, each having a threshold
	var ownTh bool                                                      // the event was triggered by a threshold of the session
	var otherThIDs []string                                             // thresholds of the other statuses of the policy counters, reset on change
	if strings.HasPrefix(thID, utils.MetaSy+utils.ConcatenatedKeySep) { // threshold created for a Sy session
		if !slices.Contains(syThresholdIDs(s.ID, pcStatuses), thID) { // threshold of another session
			return
		}
		ownTh = true
		for pcID := range statuses {
			for _, status := range pcStatuses[pcID] {
				if otherThID := syThresholdID(s.ID, pcID, status); otherThID != thID {
					otherThIDs = append(otherThIDs, otherThID)
				}
			}
		}
	}
	var sStatuses map[string]string // last statuses reported to the PCRF
	if sStatuses, err = syStatuses(s); err != nil {
		return
	}
	changed := make(map[string]string) // subscribed Policy-Counter-Identifier => new Policy-Counter-Status
	for pcID, status := range statuses {
		if _, subscribed := pcStatuses[pcID]; subscribed && status != sStatuses[pcID] {
			changed[pcID] = status
		}
	}
	if len(changed) == 0 { // nothing to notify
		return
	}
	var resCode uint32    // Result-Code of the SNA
	var snr *diam.Message // Spending-Status-Notification-Request built by the request processors
	if snr, err = da.syBuildSNR(s, changed); err == nil {
		resCode, err = da.sySendSNR(s, snr)
	}
	if err == nil {
		switch resCode {
		case diam.Success, diam.LimitedSuccess:
		case diam.UnknownSessionID: // PCRF does not know the session anymore, remove it on our side too
			utils.Logger.Info(
				fmt.Sprintf("<%s> SNA with Result-Code: <%d> for Sy session <%s>, removing it",
					utils.DiameterAgent, resCode, utils.ConcatenatedKey(s.Tenant, sessID)))
			return da.removeAgentSession(s)
		default:
			err = fmt.Errorf("SNA with Result-Code: <%d>", resCode)
		}
	}
	if err != nil { // statuses are not updated, the change is sent again on the next account change
		if ownTh {
			err = errors.Join(err, da.syResetThresholds(tnt, []string{thID}))
		}
		return
	}
	maps.Copy(sStatuses, changed)
	sySetStatuses(s, sStatuses)
	if err = da.storeAgentSession(s); err != nil {
		return
	}
	return da.syResetThresholds(tnt, otherThIDs)
}

// syBuildSNR builds the Spending-Status-Notification-Request out of the reply fields of
// the *sy request processors matching *vars.*cmd SNR, the initial SLR of the session being
// available as *req. The changed statuses are added as reports after the reply fields.
func (da *DiameterAgent) syBuildSNR(s *utils.CGREvent,
	changed map[string]string) (snr *diam.Message, err error) {
	slrFlds := utils.MapStorage(s.Event) // fields stored out of the initial SLR
	var dApp *dict.App                   // Sy application out of the dictionary
	if dApp, err = da.dictionary.App(utils.SyAppID); err != nil {
		return
	}
	reqVars := &utils.DataNode{
		Type: utils.NMMapType,
		Map: map[string]*utils.DataNode{
			utils.OriginHost:  utils.NewLeafNode(da.cgrCfg.DiameterAgentCfg().OriginHost),
			utils.OriginRealm: utils.NewLeafNode(da.cgrCfg.DiameterAgentCfg().OriginRealm),
			utils.ProductName: utils.NewLeafNode(da.cgrCfg.DiameterAgentCfg().ProductName),
			utils.MetaApp:     utils.NewLeafNode(dApp.Name),
			utils.MetaAppID:   utils.NewLeafNode(dApp.ID),
			utils.MetaCmd:     utils.NewLeafNode(utils.SNR),
		},
	} // variables available to the templates as *vars
	cgrRplyNM := &utils.DataNode{Type: utils.NMMapType, Map: map[string]*utils.DataNode{}} // shared *cgrep
	opts := utils.MapStorage{}                                                             // shared *opts
	snrNM := utils.NewOrderedNavigableMap()                                                // content of the SNR, shared among processors
	var processed bool                                                                     // at least one processor built the SNR
	for _, reqProcessor := range da.cgrCfg.DiameterAgentCfg().RequestProcessors {
		agReq := NewAgentRequest(
			slrFlds, reqVars, cgrRplyNM, snrNM, opts,
			reqProcessor.Tenant, da.cgrCfg.GeneralCfg().DefaultTenant,
			utils.FirstNonEmpty(reqProcessor.Timezone,
				da.cgrCfg.GeneralCfg().DefaultTimezone),
			da.cgrCfg, da.cache, da.fltrS, nil) // request built for this processor
		delete(opts, utils.MetaSy) // *sy is set by the request fields of each processor
		var pass bool              // the processor filters are passing
		if pass, err = da.fltrS.Pass(da.ctx, agReq.Tenant,
			reqProcessor.Filters, agReq); err != nil {
			return
		} else if !pass {
			continue
		}
		if err = agReq.SetFields(reqProcessor.RequestFields); err != nil {
			return
		}
		if !isSyRequest(agReq) && // only the Sy request processors build the SNR
			!reqProcessor.HasOpt(utils.MetaSy, nil) { // *sy set by the reply fields, as the *snr template does
			continue
		}
		if _, err = da.processSyRequest(reqProcessor, agReq, nil, nil, true); err != nil {
			return
		}
		processed = true
		if !reqProcessor.Flags.GetBool(utils.MetaContinue) {
			break
		}
	}
	if !processed {
		return nil, fmt.Errorf("no Sy request processor matching %s", utils.SNR)
	}
	snr = diam.NewRequest(utils.SyCmdSpendingStatusNotification, utils.SyAppID, da.dictionary)
	snr.Header.CommandFlags |= diam.ProxiableFlag
	if err = updateDiamMsgFromNavMap(snr, snrNM,
		da.cgrCfg.GeneralCfg().DefaultTimezone); err != nil {
		return nil, err
	}
	if err = syAddReports(snr, changed); err != nil {
		return nil, err
	}
	return
}

// findPeerConn returns the connection for a peer. It first tries the exact
// remoteAddress address, then falls back to any live connection whose CER identity
// (Origin-Host/Origin-Realm) matches, e.g. the same client after a reconnect.
func (da *DiameterAgent) findPeerConn(remoteAddress, remoteHost, remoteRealm string) (string, diam.Conn) {
	da.peersLck.Lock()
	defer da.peersLck.Unlock()
	if remoteAddress != "" {
		if c, has := da.peers[remoteAddress]; has {
			return remoteAddress, c
		}
	}
	for rmtAddr, c := range da.peers {
		if peer, ok := smpeer.FromContext(c.Context()); ok &&
			string(peer.OriginHost) == remoteHost &&
			string(peer.OriginRealm) == remoteRealm {
			return rmtAddr, c
		}
	}
	return utils.EmptyString, nil
}

// sySendSNR sends the SNR and waits for its SNA, returning the Result-Code of the SNA
func (da *DiameterAgent) sySendSNR(s *utils.CGREvent, snr *diam.Message) (resCode uint32, err error) {
	rmtAddr := utils.IfaceAsString(s.APIOpts[utils.MetaRemoteAddress]) // address of the peer the SLR came through
	rmtHost := utils.IfaceAsString(s.APIOpts[utils.MetaRemoteHost])    // Origin-Host of the peer
	rmtRlm := utils.IfaceAsString(s.APIOpts[utils.MetaRemoteRealm])    // Origin-Realm of the peer
	_, c := da.findPeerConn(rmtAddr, rmtHost, rmtRlm)                  // connection to send the SNR on
	if c == nil {
		return 0, fmt.Errorf("no connection towards address <%s> Host <%s> and Realm <%s>", rmtAddr, rmtHost, rmtRlm)
	}
	snaCh := make(chan *diam.Message, 1) // receives the SNA
	da.sy.snaLck.Lock()
	da.sy.sna[s.ID] = snaCh
	da.sy.snaLck.Unlock()
	defer func() {
		da.sy.snaLck.Lock()
		delete(da.sy.sna, s.ID)
		da.sy.snaLck.Unlock()
	}()
	if err = writeOnConn(c, snr); err != nil {
		return
	}
	select {
	case sna := <-snaCh:
		return syResultCode(sna)
	case <-time.After(da.cgrCfg.GeneralCfg().ReplyTimeout):
		return 0, utils.ErrTimedOut
	}
}

// handleSNA is used to handle all Spending-Status-Notification-Answers that are received
func (da *DiameterAgent) handleSNA(_ diam.Conn, m *diam.Message) {
	if da.sy == nil {
		return
	}
	sessID := utils.ConcatenatedKey(syAVPAsString(m, avp.SessionID),
		syAVPAsString(m, avp.OriginHost)) // Session-Id:Origin-Host of the answered SNR
	da.sy.snaLck.Lock()
	snaCh, has := da.sy.sna[sessID] // channel of the SNR waiting for the answer
	da.sy.snaLck.Unlock()
	if !has {
		utils.Logger.Warning(
			fmt.Sprintf("<%s> unexpected SNA for Sy session <%s>",
				utils.DiameterAgent, sessID))
		return
	}
	select {
	case snaCh <- m:
	default: // duplicate answer, ignore it
	}
}

// syAVPAsString returns the string value of a top level AVP, empty if missing
func syAVPAsString(m *diam.Message, code uint32) (val string) {
	a, err := m.FindAVP(code, dict.UndefinedVendorID) // the AVP within the message
	if err != nil {
		return
	}
	val, _ = diamAVPAsString(a)
	return
}

// syResultCode returns the Result-Code or the Experimental-Result-Code of the answer
func syResultCode(m *diam.Message) (resCode uint32, err error) {
	var avps []*diam.AVP // AVPs holding the result code
	if avps, err = m.FindAVPsWithPath([]any{avp.ResultCode}, dict.UndefinedVendorID); err != nil {
		return
	}
	if len(avps) == 0 {
		if avps, err = m.FindAVPsWithPath([]any{avp.ExperimentalResult, avp.ExperimentalResultCode},
			dict.UndefinedVendorID); err != nil {
			return
		}
	}
	if len(avps) == 0 {
		return 0, utils.NewErrMandatoryIeMissing(utils.ResultCode)
	}
	var data any // value of the result code
	if data, err = diamAVPAsIface(avps[0]); err != nil {
		return
	}
	var isUint bool // the result code has the expected type
	if resCode, isUint = data.(uint32); !isUint {
		return 0, fmt.Errorf("invalid result code: <%v>", data)
	}
	return
}
