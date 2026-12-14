//go:build integration

// Copyright ITsysCOM GmbH
// SPDX-License-Identifier: AGPL-3.0-or-later

package agents

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/cgrates/cgrates/config"
	"github.com/cgrates/cgrates/engine"
	"github.com/cgrates/cgrates/servmanager"
	"github.com/cgrates/cgrates/sessions"
	"github.com/cgrates/cgrates/utils"
	"github.com/cgrates/go-diameter/diam"
	"github.com/cgrates/go-diameter/diam/avp"
	"github.com/cgrates/go-diameter/diam/datatype"
	"github.com/cgrates/go-diameter/diam/dict"
)

// diamSySNR is the expected SNR sent by DiameterAgent, formatted with the SNR header, the Sy Session-Id,
// the status of the Monthly policy counter and the padding of that status
const diamSySNR = `Spending-Status-Notification-Request (SNR)
%s
	Session-Id {Code:263,Flags:0x40,Length:16,VendorId:0,Value:UTF8String{%s},Padding:1}
	Auth-Application-Id {Code:258,Flags:0x40,Length:12,VendorId:0,Value:Unsigned32{16777302}}
	Origin-Host {Code:264,Flags:0x40,Length:20,VendorId:0,Value:DiameterIdentity{CGR-DA-DH},Padding:3}
	Origin-Realm {Code:296,Flags:0x40,Length:24,VendorId:0,Value:DiameterIdentity{dr-cgrates.org},Padding:2}
	Destination-Realm {Code:283,Flags:0x40,Length:20,VendorId:0,Value:DiameterIdentity{cgrates.org},Padding:1}
	Destination-Host {Code:293,Flags:0x40,Length:20,VendorId:0,Value:DiameterIdentity{Sy-CGR-DA},Padding:3}
	Policy-Counter-Status-Report {Code:2903,Flags:0xc0,Length:56,VendorId:10415,Value:Grouped{
		Policy-Counter-Identifier {Code:2901,Flags:0xc0,Length:20,VendorId:10415,Value:UTF8String{Monthly},Padding:1},
		Policy-Counter-Status {Code:2902,Flags:0xc0,Length:24,VendorId:10415,Value:UTF8String{%s},Padding:%d},
	}}
`

// diamSyResultCode returns the Result-Code of an answer
func diamSyResultCode(t *testing.T, reply *diam.Message) string {
	t.Helper()
	if reply == nil {
		t.Fatal("received empty reply")
	}
	avps, err := reply.FindAVPsWithPath([]any{"Result-Code"}, dict.UndefinedVendorID)
	if err != nil {
		t.Fatal(err)
	}
	if len(avps) == 0 {
		t.Fatal("missing AVPs in reply: ", reply.PrettyDump())
	}
	rc, err := diamAVPAsString(avps[0])
	if err != nil {
		t.Fatal(err)
	}
	return rc
}

// diamSyPolicyCounterStatus returns the status of the policy counter reported in the message
func diamSyPolicyCounterStatus(t *testing.T, m *diam.Message) string {
	t.Helper()
	avps, err := m.FindAVPsWithPath([]any{"Policy-Counter-Status-Report", "Policy-Counter-Status"},
		dict.UndefinedVendorID)
	if err != nil {
		t.Fatal(err)
	}
	if len(avps) == 0 { // no status known
		return ""
	}
	if len(avps) != 1 {
		t.Fatalf("expected one Policy-Counter-Status-Report in: %s", m)
	}
	status, err := diamAVPAsString(avps[0])
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func TestDiamSyGeneral(t *testing.T) {
	var dbCfg engine.DBCfg // database the engine runs with
	switch *utils.DBType {
	case utils.MetaInternal:
		dbCfg = engine.InternalDBCfg
	case utils.MetaRedis:
		dbCfg = engine.RedisDBCfg
	case utils.MetaMySQL:
		dbCfg = engine.MySQLDBCfg
	case utils.MetaMongo:
		dbCfg = engine.MongoDBCfg
	case utils.MetaPostgres:
		dbCfg = engine.PostgresDBCfg
	default:
		t.Fatal("unsupported dbtype value")
	}
	const diamSyCfg = `{
"general": {
	"defaultTenant": "cgrates.org"
},
"admins": {
	"enabled": true
},
"accounts": {
	"enabled": true,
	"conns": {
		"*thresholds": [{"connIDs": ["*localhost"]}]
	},
	"opts": {
		"*thresholds": [{"tenant": "*any", "filterIDs": [], "value": "true"}] // every account change reported to ThresholdS
	}
},
"thresholds": {
	"enabled": true,
	"storeInterval": "-1",
	"conns": {
		"*actions": [{"connIDs": ["*localhost"]}]
	}
},
"actions": {
	"enabled": true,
	"conns": {
		"*agents": [{"connIDs": ["*localhost"]}]
	}
},
"sessions": {
	"enabled": true,
	"conns": {
		"*accounts": [{"connIDs": ["*localhost"]}]
	}
},
"radiusAgent": { // runs together with DiameterAgent, both receiving the events published by ActionS
	"enabled": true,
	"listeners": [{"network": "udp", "authAddress": "127.0.0.1:18120", "acctAddress": "127.0.0.1:18130"}],
	"clientDictionaries": {"*default": []}
},
"httpAgent": [
	{"id": "SyTandem", "url": "/sy_tandem", "requestPayload": "*url", "replyPayload": "*xml", "requestProcessors": []}
],
"diameterAgent": {
	"enabled": true,
	"originHost": "CGR-DA-DH",
	"originRealm": "dr-cgrates.org",
	"conns": {
		"*sessions": [{"connIDs": ["*birpc_internal"]}],
		"*accounts": [{"connIDs": ["*localhost"]}],
		"*thresholds": [{"connIDs": ["*localhost"]}],
		"*admins": [{"connIDs": ["*localhost"]}]
	},
	"requestProcessors": [
		{
			"id": "GyInitial",
			"filters": ["*string:~*vars.*cmd:CCR", "*string:~*req.CC-Request-Type:1"],
			"flags": ["*sessions"],
			"requestFields": [
				{"tag": "Session", "path": "*opts.*session", "type": "*constant", "value": "true"},
				{"tag": "Accounts", "path": "*opts.*accounts", "type": "*constant", "value": "true"},
				{"tag": "Debit", "path": "*opts.*debit", "type": "*constant", "value": "true"},
				{"tag": "Usage", "path": "*opts.*usage", "type": "*constant", "value": "2048"},
				{"tag": "OriginID", "path": "*opts.*originID", "type": "*variable",
					"value": "~*req.Session-Id", "mandatory": true},
				{"tag": "ToR", "path": "*cgreq.ToR", "type": "*constant", "value": "*data"},
				{"tag": "Account", "path": "*cgreq.Account", "type": "*variable",
					"value": "~*req.Subscription-Id.Subscription-Id-Data[~Subscription-Id-Type(0)]", "mandatory": true},
				{"tag": "Destination", "path": "*cgreq.Destination", "type": "*variable",
					"value": "~*req.Service-Information.PS-Information.Called-Station-Id", "mandatory": true}
			],
			"replyFields": [
				{"tag": "CCATemplate", "type": "*template", "value": "*cca"},
				{"tag": "ResultCode", "filters": ["*notempty:~*cgrep.Error:"],
					"path": "*rep.Result-Code", "type": "*constant", "value": "5030", "blocker": true}
			]
		},
		{
			"id": "GyUpdate",
			"filters": ["*string:~*vars.*cmd:CCR", "*string:~*req.CC-Request-Type:2"],
			"flags": ["*sessions"],
			"requestFields": [
				{"tag": "Session", "path": "*opts.*session", "type": "*constant", "value": "true"},
				{"tag": "Accounts", "path": "*opts.*accounts", "type": "*constant", "value": "true"},
				{"tag": "Debit", "path": "*opts.*debit", "type": "*constant", "value": "true"},
				{"tag": "Usage", "path": "*opts.*usage", "type": "*variable",
					"value": "~*req.Multiple-Services-Credit-Control.Used-Service-Unit.CC-Total-Octets", "mandatory": true},
				{"tag": "OriginID", "path": "*opts.*originID", "type": "*variable",
					"value": "~*req.Session-Id", "mandatory": true},
				{"tag": "ToR", "path": "*cgreq.ToR", "type": "*constant", "value": "*data"},
				{"tag": "Account", "path": "*cgreq.Account", "type": "*variable",
					"value": "~*req.Subscription-Id.Subscription-Id-Data[~Subscription-Id-Type(0)]", "mandatory": true},
				{"tag": "Destination", "path": "*cgreq.Destination", "type": "*variable",
					"value": "~*req.Service-Information.PS-Information.Called-Station-Id", "mandatory": true}
			],
			"replyFields": [
				{"tag": "CCATemplate", "type": "*template", "value": "*cca"},
				{"tag": "ResultCode", "filters": ["*notempty:~*cgrep.Error:"],
					"path": "*rep.Result-Code", "type": "*constant", "value": "5030", "blocker": true}
			]
		},
		{
			"id": "GyTerminate",
			"filters": ["*string:~*vars.*cmd:CCR", "*string:~*req.CC-Request-Type:3"],
			"flags": ["*sessions"],
			"requestFields": [
				{"tag": "Session", "path": "*opts.*session", "type": "*constant", "value": "true"},
				{"tag": "Terminate", "path": "*opts.*terminate", "type": "*constant", "value": "true"},
				{"tag": "OriginID", "path": "*opts.*originID", "type": "*variable",
					"value": "~*req.Session-Id", "mandatory": true},
				{"tag": "ToR", "path": "*cgreq.ToR", "type": "*constant", "value": "*data"},
				{"tag": "Account", "path": "*cgreq.Account", "type": "*variable",
					"value": "~*req.Subscription-Id.Subscription-Id-Data[~Subscription-Id-Type(0)]", "mandatory": true},
				{"tag": "Destination", "path": "*cgreq.Destination", "type": "*variable",
					"value": "~*req.Service-Information.PS-Information.Called-Station-Id", "mandatory": true}
			],
			"replyFields": [
				{"tag": "CCATemplate", "type": "*template", "value": "*cca"},
				{"tag": "ResultCode", "filters": ["*notempty:~*cgrep.Error:"],
					"path": "*rep.Result-Code", "type": "*constant", "value": "5030", "blocker": true}
			]
		},
		{
			"id": "SyLimitInitial",
			"filters": ["*string:~*vars.*cmd:SLR", "*string:~*req.SL-Request-Type:0"],
			"flags": ["*none"],
			"requestFields": [
				{"tag": "SLR", "type": "*template", "value": "*slr"},
				{"tag": "MonthlyNormal", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_NORMAL", "type": "*group",
					"value": "*gte:~*asm.BalanceSummaries.balance_data.Units:1024"},
				{"tag": "MonthlyNormalChanged", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_NORMAL", "type": "*group",
					"value": "*noteq:~*req.BalanceSummaries.balance_data.Initial:~*req.BalanceSummaries.balance_data.Units"},
				{"tag": "MonthlyThrottle", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_THROTTLE", "type": "*group",
					"value": "*lt:~*asm.BalanceSummaries.balance_data.Units:1024"},
				{"tag": "MonthlyThrottleChanged", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_THROTTLE", "type": "*group",
					"value": "*noteq:~*req.BalanceSummaries.balance_data.Initial:~*req.BalanceSummaries.balance_data.Units"}
			],
			"replyFields": [{"tag": "SLA", "type": "*template", "value": "*sla"}]
		},
		{
			"id": "SyLimitIntermediate",
			"filters": ["*string:~*vars.*cmd:SLR", "*string:~*req.SL-Request-Type:1"],
			"flags": ["*none"],
			"requestFields": [
				{"tag": "SLR", "type": "*template", "value": "*slr"},
				{"tag": "MonthlyNormal", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_NORMAL", "type": "*group",
					"value": "*gte:~*asm.BalanceSummaries.balance_data.Units:1024"},
				{"tag": "MonthlyNormalChanged", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_NORMAL", "type": "*group",
					"value": "*noteq:~*req.BalanceSummaries.balance_data.Initial:~*req.BalanceSummaries.balance_data.Units"},
				{"tag": "MonthlyThrottle", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_THROTTLE", "type": "*group",
					"value": "*lt:~*asm.BalanceSummaries.balance_data.Units:1024"},
				{"tag": "MonthlyThrottleChanged", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_THROTTLE", "type": "*group",
					"value": "*noteq:~*req.BalanceSummaries.balance_data.Initial:~*req.BalanceSummaries.balance_data.Units"}
			],
			"replyFields": [{"tag": "SLA", "type": "*template", "value": "*sla"}]
		},
		{
			"id": "SyTerminate",
			"filters": ["*string:~*vars.*cmd:STR", "*string:~*vars.*appid:16777302"],
			"flags": ["*none"],
			"requestFields": [{"tag": "STR", "type": "*template", "value": "*str"}],
			"replyFields": [{"tag": "STA", "type": "*template", "value": "*sta"}]
		},
		{
			"id": "SyNotification",
			"filters": ["*string:~*vars.*cmd:SNR"],
			"flags": ["*none"],
			"replyFields": [{"tag": "SNR", "type": "*template", "value": "*snr"}]
		}
	]
}
}`

	ng := engine.TestEngine{
		ConfigJSON: diamSyCfg,
		DBCfg:      dbCfg,
		Encoding:   *utils.Encoding,
		TpFiles: map[string]string{
			utils.AccountsCsv: `#Tenant,ID,FilterIDs,Weights,Blockers,Opts,BalanceID,BalanceFilterIDs,BalanceWeights,BalanceBlockers,BalanceType,BalanceUnits,BalanceUnitFactors,BalanceOpts,BalanceCostIncrements,BalanceAttributeIDs,BalanceRateProfileIDs,ThresholdIDs
cgrates.org,1001,*string:~*req.Account:1001,;10,,,balance_data,,;10,,*abstract,3072,,,;0;0;;1,,,`,
		},
		LogBuffer: &bytes.Buffer{},
	}
	// t.Cleanup(func() { fmt.Println(ng.LogBuffer) })
	client, cfg := ng.Run(t)
	syTestWaitListener(t, cfg)
	// the agents run together, each registered on the AgentV1 service receiving the published events
	for _, svcID := range []string{utils.DiameterAgent, utils.RadiusAgent, utils.HTTPAgent} {
		var status map[string]string
		for range 100 {
			if err := client.Call(context.Background(), utils.ServiceManagerV1ServiceStatus,
				&servmanager.ArgsServiceID{ServiceID: svcID}, &status); err != nil {
				t.Fatal(err)
			}
			if status[svcID] == utils.StateServiceUP {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if status[svcID] != utils.StateServiceUP {
			t.Fatalf("service %s not started: %v", svcID, status)
		}
	}

	// checkBalance checks the units left on the data balance of account 1001
	checkBalance := func(t *testing.T, exp int64) {
		t.Helper()
		var acnt utils.Account // account 1001 as stored by AccountS
		if err := client.Call(context.Background(), utils.AdminSv1GetAccount,
			&utils.TenantIDWithAPIOpts{TenantID: &utils.TenantID{Tenant: "cgrates.org", ID: "1001"}}, &acnt); err != nil {
			t.Fatalf("AdminSv1.GetAccount unexpected err: %v", err)
		}
		if bal, has := acnt.Balances["balance_data"]; !has {
			t.Errorf("missing balance_data in account: %s", utils.ToJSON(acnt))
		} else if bal.Units.Compare(utils.NewDecimal(exp, 0)) != 0 {
			t.Errorf("balance_data units: %s, want: %d", bal.Units, exp)
		}
	}
	// checkActiveSessions checks the number of sessions in SessionS, Sy sessions not being part of them
	checkActiveSessions := func(t *testing.T, exp int) {
		t.Helper()
		var replyActSess []*sessions.ExternalSession // active sessions in SessionS
		err := client.Call(context.Background(), utils.SessionSv1GetActiveSessions,
			new(utils.SessionFilter), &replyActSess)
		if exp == 0 {
			if err == nil || err.Error() != utils.ErrNotFound.Error() {
				t.Errorf("expected error <%v>, received <%v>", utils.ErrNotFound, err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(replyActSess) != exp {
			t.Errorf("expected %d active sessions, received <%s>", exp, utils.ToJSON(replyActSess))
		}
	}

	// Start monitoring SL
	diamClientSy, err := NewDiameterClient(cfg.DiameterAgentCfg().Listeners[0].Address, "Sy-CGR-DA",
		"cgrates.org", cfg.DiameterAgentCfg().VendorID,
		cfg.DiameterAgentCfg().ProductName, utils.DiameterFirmwareRevision,
		cfg.DiameterAgentCfg().DictionariesPath, cfg.DiameterAgentCfg().DictionariesAppendDefaults,
		cfg.DiameterAgentCfg().Listeners[0].Network)
	if err != nil {
		t.Fatal(err)
	}
	defer diamClientSy.Close()
	syOriginID := utils.UUIDSha1Prefix() // Session-Id of the Sy session
	slr := diam.NewRequest(diam.SpendingLimit, syAppID, nil)
	slr.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String(syOriginID))
	slr.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity("Sy-CGR-DA"))
	slr.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity("cgrates.org"))
	slr.NewAVP(avp.DestinationHost, avp.Mbit, 0, datatype.DiameterIdentity("CGR-DA-DH"))
	slr.NewAVP(avp.DestinationRealm, avp.Mbit, 0, datatype.DiameterIdentity("dr-cgrates.org"))
	slr.NewAVP(avp.AuthApplicationID, avp.Mbit, 0, datatype.Unsigned32(syAppID))
	slr.NewAVP(avp.SLRequestType, avp.Vbit, 10415, datatype.Enumerated(0)) // INITIAL_REQUEST (0)
	slr.NewAVP(avp.SubscriptionID, avp.Mbit, 0, &diam.GroupedAVP{
		AVP: []*diam.AVP{
			diam.NewAVP(avp.SubscriptionIDType, avp.Mbit, 0, datatype.Enumerated(0)),
			diam.NewAVP(avp.SubscriptionIDData, avp.Mbit, 0, datatype.UTF8String("1001")), // Subscription-Id-Data (MSISDN)
		}})
	slr.NewAVP(avp.SubscriptionID, avp.Mbit, 0, &diam.GroupedAVP{
		AVP: []*diam.AVP{
			diam.NewAVP(avp.SubscriptionIDType, avp.Mbit, 0, datatype.Enumerated(1)),
			diam.NewAVP(avp.SubscriptionIDData, avp.Mbit, 0, datatype.UTF8String("104502200011")), // Subscription-Id-Data (IMSI)
		}})
	reply, err := diamClientSy.RoundTrip(slr, 2*time.Second) // SLA of the initial SLR
	if err != nil {
		t.Fatal(err)
	}
	if rc := diamSyResultCode(t, reply); rc != "2001" {
		t.Errorf("Result-Code=%s, want 2001", rc)
	}
	if status := diamSyPolicyCounterStatus(t, reply); status != "THD_NORMAL" {
		t.Errorf("Policy-Counter-Status=%s, want THD_NORMAL", status)
	}
	checkBalance(t, 3072)
	checkActiveSessions(t, 0) // the Sy session is handled by DiameterAgent, outside SessionS

	// DiameterAgent created one threshold profile per status of the Monthly policy counter for the Sy session
	sySessID := utils.ConcatenatedKey(syOriginID, "Sy-CGR-DA") // ID of the Sy session
	thNormalID := utils.ConcatenatedKey(utils.MetaSy, sySessID, "Monthly", "THD_NORMAL")
	thThrottleID := utils.ConcatenatedKey(utils.MetaSy, sySessID, "Monthly", "THD_THROTTLE")
	var tIDs []string // IDs of the thresholds in ThresholdS
	if err := client.Call(context.Background(), utils.ThresholdSv1GetThresholdIDs,
		&utils.TenantWithAPIOpts{Tenant: "cgrates.org"}, &tIDs); err != nil {
		t.Error(err)
	}
	slices.Sort(tIDs)
	if exp := []string{thNormalID, thThrottleID}; !slices.Equal(tIDs, exp) {
		t.Errorf("expected <%v>, received <%v>", exp, tIDs)
	}
	var thPrf utils.ThresholdProfile // THD_THROTTLE profile
	if err := client.Call(context.Background(), utils.AdminSv1GetThresholdProfile,
		&utils.TenantIDWithAPIOpts{TenantID: &utils.TenantID{Tenant: "cgrates.org", ID: thThrottleID}}, &thPrf); err != nil {
		t.Fatal(err)
	}
	syTestCheckExpiry(t, &thPrf)
	if exp := (utils.ThresholdProfile{
		Tenant: "cgrates.org",
		ID:     thThrottleID,
		FilterIDs: []string{"*string:~*req.ID:1001", "*string:~*opts.*eventType:*account",
			"*lt:~*asm.BalanceSummaries.balance_data.Units:1024",
			"*noteq:~*req.BalanceSummaries.balance_data.Initial:~*req.BalanceSummaries.balance_data.Units"},
		MaxHits:          -1,
		ActionProfileIDs: []string{utils.MetaPublishEvent},
		Async:            true,
		Opts:             map[string]any{utils.OptsSyThresholdID: thThrottleID},
		Message:          "Monthly:THD_THROTTLE",
	}); !reflect.DeepEqual(exp, thPrf) {
		t.Errorf("expected %s, received %s", utils.ToJSON(exp), utils.ToJSON(thPrf))
	}
	if snr := diamClientSy.ReceivedMessage(300 * time.Millisecond); snr != nil {
		t.Errorf("unexpected SNR: %s", snr) // the current status is reported within the SLA only
	}

	diamClientRo, err := NewDiameterClient(cfg.DiameterAgentCfg().Listeners[0].Address, "CGR-DA",
		"cgrates.org", cfg.DiameterAgentCfg().VendorID,
		cfg.DiameterAgentCfg().ProductName, utils.DiameterFirmwareRevision,
		cfg.DiameterAgentCfg().DictionariesPath, cfg.DiameterAgentCfg().DictionariesAppendDefaults,
		cfg.DiameterAgentCfg().Listeners[0].Network)
	if err != nil {
		t.Fatal(err)
	}
	defer diamClientRo.Close()

	ccrOriginID := utils.UUIDSha1Prefix() // Session-Id of the Gy session
	// newCCR builds a Gy CCR of the given CC-Request-Type, reporting the used octets when not 0
	newCCR := func(reqType, reqNr int, usedOctets uint64) *diam.Message {
		ccr := diam.NewRequest(diam.CreditControl, 4, nil)
		ccr.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String(ccrOriginID))
		ccr.NewAVP(avp.AuthApplicationID, avp.Mbit, 0, datatype.Unsigned32(4))
		ccr.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity("CGR-DA"))
		ccr.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity("cgrates.org"))
		ccr.NewAVP(avp.DestinationRealm, avp.Mbit, 0, datatype.DiameterIdentity("dr-cgrates.org"))
		ccr.NewAVP(avp.ServiceContextID, avp.Mbit, 0, datatype.UTF8String("message@DiamItCCRData"))
		ccr.NewAVP(avp.CCRequestType, avp.Mbit, 0, datatype.Enumerated(reqType))
		ccr.NewAVP(avp.CCRequestNumber, avp.Mbit, 0, datatype.Unsigned32(reqNr))
		ccr.NewAVP(avp.DestinationHost, avp.Mbit, 0, datatype.DiameterIdentity("CGR-DA-DH"))
		ccr.NewAVP(avp.OriginStateID, avp.Mbit, 0, datatype.Unsigned32(time.Now().Unix()))
		ccr.NewAVP(avp.EventTimestamp, avp.Mbit, 0, datatype.Time(time.Date(2018, 10, 5, 11, 43, 10, 0, time.UTC)))
		ccr.NewAVP(avp.SubscriptionID, avp.Mbit, 0, &diam.GroupedAVP{
			AVP: []*diam.AVP{
				diam.NewAVP(avp.SubscriptionIDType, avp.Mbit, 0, datatype.Enumerated(0)),
				diam.NewAVP(avp.SubscriptionIDData, avp.Mbit, 0, datatype.UTF8String("1001")), // Subscription-Id-Data
			}})
		ccr.NewAVP(avp.SubscriptionID, avp.Mbit, 0, &diam.GroupedAVP{
			AVP: []*diam.AVP{
				diam.NewAVP(avp.SubscriptionIDType, avp.Mbit, 0, datatype.Enumerated(1)),
				diam.NewAVP(avp.SubscriptionIDData, avp.Mbit, 0, datatype.UTF8String("104502200011")), // Subscription-Id-Data
			}})
		if reqType == 3 {
			ccr.NewAVP(avp.TerminationCause, avp.Mbit, 0, datatype.Enumerated(1))
		}
		ccr.NewAVP(avp.MultipleServicesIndicator, avp.Mbit, 0, datatype.Enumerated(1))
		mscc := []*diam.AVP{ // Multiple-Services-Credit-Control content
			diam.NewAVP(avp.RatingGroup, avp.Mbit, 0, datatype.Unsigned32(20000)), // Rating-Group
		}
		if usedOctets != 0 {
			mscc = append(mscc, diam.NewAVP(avp.UsedServiceUnit, avp.Mbit, 0, &diam.GroupedAVP{ // Used-Service-Unit
				AVP: []*diam.AVP{
					diam.NewAVP(avp.CCTotalOctets, avp.Mbit, 0, datatype.Unsigned64(usedOctets)),    // CC-Total-Octets
					diam.NewAVP(avp.CCInputOctets, avp.Mbit, 0, datatype.Unsigned64(usedOctets/2)),  // CC-Input-Octets
					diam.NewAVP(avp.CCOutputOctets, avp.Mbit, 0, datatype.Unsigned64(usedOctets/2)), // CC-Output-Octets
				},
			}))
		}
		ccr.NewAVP(avp.MultipleServicesCreditControl, avp.Mbit, 0, &diam.GroupedAVP{AVP: mscc})
		ccr.NewAVP(avp.ServiceInformation, avp.Mbit, 10415,
			&diam.GroupedAVP{
				AVP: []*diam.AVP{
					diam.NewAVP(avp.PSInformation, avp.Mbit, 10415,
						&diam.GroupedAVP{
							AVP: []*diam.AVP{
								diam.NewAVP(avp.CalledStationID, avp.Mbit, 0, datatype.UTF8String("itsyscom")),
								diam.NewAVP(avp.TGPPSGSNMCCMNC, avp.Mbit, 10415, datatype.OctetString("1002")),
							},
						},
					),
				},
			},
		)
		return ccr
	}
	// answerSNR waits for the SNR of the Sy session, checks the status it reports and answers it with an SNA
	answerSNR := func(status string) (snaSent chan struct{}) {
		snaSent = make(chan struct{})
		go func() {
			defer close(snaSent)
			snr := diamClientSy.ReceivedMessage(2 * time.Second) // SNR sent by DiameterAgent
			if snr == nil {
				t.Error("no SNR received")
				return
			}
			if exp := fmt.Sprintf(diamSySNR, snr.Header, syOriginID, status, 24-12-len(status)); exp != snr.String() {
				t.Errorf("expected \n<%v>, \nreceived \n<%v>", exp, snr.String())
			}
			sna := snr.Answer(diam.Success)
			sna.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String(syOriginID))
			sna.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity("Sy-CGR-DA"))
			sna.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity("cgrates.org"))
			if err := diamClientSy.SendMessage(sna); err != nil {
				t.Errorf("failed to send diameter message: %v", err)
			}
		}()
		return
	}
	// waitSNA waits for the SNA to be sent
	waitSNA := func(t *testing.T, snaSent chan struct{}) {
		t.Helper()
		select {
		case <-snaSent:
		case <-time.After(5 * time.Second):
			t.Fatal("took too long to get reply from SNR")
		}
	}

	// CCR-I: 2048 units debited, the balance stays at THD_NORMAL so no SNR is sent
	if reply, err = diamClientRo.RoundTrip(newCCR(1, 0, 0), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if rc := diamSyResultCode(t, reply); rc != "2001" {
		t.Errorf("Result-Code=%s, want 2001", rc)
	}
	checkBalance(t, 1024)
	checkActiveSessions(t, 1) // only the Gy session is in SessionS
	if snr := diamClientSy.ReceivedMessage(300 * time.Millisecond); snr != nil {
		t.Errorf("unexpected SNR: %s", snr)
	}

	// CCR-U: 2050 used octets debited, the balance goes to THD_THROTTLE and an SNR is sent
	snaSent := answerSNR("THD_THROTTLE") // closed once the SNA is sent
	if reply, err = diamClientRo.RoundTrip(newCCR(2, 1, 2050), 5*time.Second); err != nil {
		t.Fatal(err)
	}
	waitSNA(t, snaSent)
	if rc := diamSyResultCode(t, reply); rc != "2001" {
		t.Errorf("Result-Code=%s, want 2001", rc)
	}
	checkBalance(t, 0)
	checkActiveSessions(t, 1)

	// top up the account (sending another SNR to PCRF)
	snaSent = answerSNR("THD_NORMAL")
	var actRply string // reply of the balance top up
	if err := client.Call(context.Background(), utils.AccountSv1ActionSetBalance, &utils.ArgsActSetBalance{
		Tenant:    "cgrates.org",
		AccountID: "1001",
		Diktats:   []*utils.BalDiktat{{Path: "*balance.balance_data.Units", Value: "3072"}},
		Reset:     true,
		APIOpts:   map[string]any{utils.MetaThresholds: true},
	}, &actRply); err != nil {
		t.Errorf("AccountSv1.ActionSetBalance failed unexpectedly: %v", err)
	}
	waitSNA(t, snaSent)
	checkBalance(t, 3072)

	// spend balance again (CCR-U), sending an SNR on THD_THROTTLE
	snaSent = answerSNR("THD_THROTTLE")
	if reply, err = diamClientRo.RoundTrip(newCCR(2, 2, 2050), 5*time.Second); err != nil {
		t.Fatal(err)
	}
	waitSNA(t, snaSent)
	if rc := diamSyResultCode(t, reply); rc != "2001" {
		t.Errorf("Result-Code=%s, want 2001", rc)
	}
	checkBalance(t, 1022)

	// intermediate SLR for the policy counter, the SLA reporting its current status
	slri := diam.NewRequest(diam.SpendingLimit, syAppID, nil)
	slri.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String(syOriginID))
	slri.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity("Sy-CGR-DA"))
	slri.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity("cgrates.org"))
	slri.NewAVP(avp.DestinationHost, avp.Mbit, 0, datatype.DiameterIdentity("CGR-DA-DH"))
	slri.NewAVP(avp.DestinationRealm, avp.Mbit, 0, datatype.DiameterIdentity("dr-cgrates.org"))
	slri.NewAVP(avp.AuthApplicationID, avp.Mbit, 0, datatype.Unsigned32(syAppID))
	slri.NewAVP(avp.SLRequestType, avp.Vbit, 10415, datatype.Enumerated(1)) // INTERMEDIATE_REQUEST (1)
	slri.NewAVP(utils.PolicyCounterIdentifier, avp.Mbit|avp.Vbit, 10415, datatype.UTF8String("Monthly"))
	if reply, err = diamClientSy.RoundTrip(slri, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if rc := diamSyResultCode(t, reply); rc != "2001" {
		t.Errorf("Result-Code=%s, want 2001", rc)
	}
	if status := diamSyPolicyCounterStatus(t, reply); status != "THD_THROTTLE" {
		t.Errorf("Policy-Counter-Status=%s, want THD_THROTTLE", status)
	}
	checkBalance(t, 1022) // balance shouldnt be changed from SLR update
	checkActiveSessions(t, 1)

	// CCR-T: no usage reported, so no debit
	if reply, err = diamClientRo.RoundTrip(newCCR(3, 3, 0), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if rc := diamSyResultCode(t, reply); rc != "2001" {
		t.Errorf("Result-Code=%s, want 2001", rc)
	}
	checkBalance(t, 1022)
	checkActiveSessions(t, 0)

	// STR ends the Sy session, removing its threshold profiles
	str := diam.NewRequest(diam.SessionTermination, syAppID, nil)
	str.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String(syOriginID))
	str.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity("Sy-CGR-DA"))
	str.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity("cgrates.org"))
	str.NewAVP(avp.DestinationHost, avp.Mbit, 0, datatype.DiameterIdentity("CGR-DA-DH"))
	str.NewAVP(avp.DestinationRealm, avp.Mbit, 0, datatype.DiameterIdentity("dr-cgrates.org"))
	str.NewAVP(avp.AuthApplicationID, avp.Mbit, 0, datatype.Unsigned32(syAppID))
	str.NewAVP(avp.TerminationCause, avp.Mbit, 0, datatype.Enumerated(1))
	if reply, err = diamClientSy.RoundTrip(str, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if rc := diamSyResultCode(t, reply); rc != "2001" {
		t.Errorf("Result-Code=%s, want 2001", rc)
	}
	checkBalance(t, 1022)
	if err := client.Call(context.Background(), utils.ThresholdSv1GetThresholdIDs,
		&utils.TenantWithAPIOpts{Tenant: "cgrates.org"}, &tIDs); err != nil {
		t.Error(err)
	} else if len(tIDs) != 0 {
		t.Errorf("expected the threshold profiles of the Sy session removed, received <%v>", tIDs)
	}

	// no SNR is sent once the Sy session ended, ThresholdS having no threshold left for the account
	if err := client.Call(context.Background(), utils.AccountSv1ActionSetBalance, &utils.ArgsActSetBalance{
		Tenant:    "cgrates.org",
		AccountID: "1001",
		Diktats:   []*utils.BalDiktat{{Path: "*balance.balance_data.Units", Value: "3072"}},
		Reset:     true,
		APIOpts:   map[string]any{utils.MetaThresholds: true},
	}, &actRply); err != nil {
		t.Error(err)
	}
	checkBalance(t, 3072)
	if snr := diamClientSy.ReceivedMessage(300 * time.Millisecond); snr != nil {
		t.Errorf("unexpected message after STR: %s", snr)
	}

}

// ActionS has no *agents connections, the SNR reaching DiameterAgent only through the *agentConnIDs
// of the *publishEvent action, set by storing an action profile which replaces the internal one.
func TestDiamSyPublishConnIDs(t *testing.T) {
	var dbCfg engine.DBCfg
	switch *utils.DBType {
	case utils.MetaInternal:
		dbCfg = engine.InternalDBCfg
	case utils.MetaRedis:
		dbCfg = engine.RedisDBCfg
	case utils.MetaMySQL:
		dbCfg = engine.MySQLDBCfg
	case utils.MetaMongo:
		dbCfg = engine.MongoDBCfg
	case utils.MetaPostgres:
		dbCfg = engine.PostgresDBCfg
	default:
		t.Fatal("unsupported dbtype value")
	}
	ng := engine.TestEngine{
		ConfigJSON: `{
"general": {
	"defaultTenant": "cgrates.org"
},
"admins": {
	"enabled": true
},
"accounts": {
	"enabled": true,
	"conns": {
		"*thresholds": [{"connIDs": ["*localhost"]}]
	}
},
"thresholds": {
	"enabled": true,
	"storeInterval": "-1",
	"conns": {
		"*actions": [{"connIDs": ["*localhost"]}]
	}
},
"actions": {
	"enabled": true
},
"diameterAgent": {
	"enabled": true,
	"originHost": "CGR-DA-DH",
	"originRealm": "dr-cgrates.org",
	"conns": {
		"*sessions": [],
		"*accounts": [{"connIDs": ["*localhost"]}],
		"*thresholds": [{"connIDs": ["*localhost"]}],
		"*admins": [{"connIDs": ["*localhost"]}]
	},
	"requestProcessors": [
		{
			"id": "SyLimitInitial",
			"filters": ["*string:~*vars.*cmd:SLR", "*string:~*req.SL-Request-Type:0"],
			"flags": ["*none"],
			"requestFields": [
				{"tag": "SLR", "type": "*template", "value": "*slr"},
				{"tag": "MonthlyNormal", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_NORMAL", "type": "*group",
					"value": "*gte:~*asm.BalanceSummaries.balance_data.Units:1024"},
				{"tag": "MonthlyNormalChanged", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_NORMAL", "type": "*group",
					"value": "*noteq:~*req.BalanceSummaries.balance_data.Initial:~*req.BalanceSummaries.balance_data.Units"},
				{"tag": "MonthlyThrottle", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_THROTTLE", "type": "*group",
					"value": "*lt:~*asm.BalanceSummaries.balance_data.Units:1024"},
				{"tag": "MonthlyThrottleChanged", "filters": ["*notempty:~*cgreq.Account:"],
					"path": "*opts.*syPolicies.Monthly.THD_THROTTLE", "type": "*group",
					"value": "*noteq:~*req.BalanceSummaries.balance_data.Initial:~*req.BalanceSummaries.balance_data.Units"}
			],
			"replyFields": [{"tag": "SLA", "type": "*template", "value": "*sla"}]
		},
		{
			"id": "SyTerminate",
			"filters": ["*string:~*vars.*cmd:STR", "*string:~*vars.*appid:16777302"],
			"flags": ["*none"],
			"requestFields": [{"tag": "STR", "type": "*template", "value": "*str"}],
			"replyFields": [{"tag": "STA", "type": "*template", "value": "*sta"}]
		},
		{
			"id": "SyNotification",
			"filters": ["*string:~*vars.*cmd:SNR"],
			"flags": ["*none"],
			"replyFields": [{"tag": "SNR", "type": "*template", "value": "*snr"}]
		}
	]
}
}`,
		DBCfg:    dbCfg,
		Encoding: *utils.Encoding,
		TpFiles: map[string]string{
			utils.AccountsCsv: `#Tenant,ID,FilterIDs,Weights,Blockers,Opts,BalanceID,BalanceFilterIDs,BalanceWeights,BalanceBlockers,BalanceType,BalanceUnits,BalanceUnitFactors,BalanceOpts,BalanceCostIncrements,BalanceAttributeIDs,BalanceRateProfileIDs,ThresholdIDs
cgrates.org,1001,*string:~*req.Account:1001,;10,,,balance_data,,;10,,*abstract,3072,,,;0;0;;1,,,`,
		},
		LogBuffer: &bytes.Buffer{},
	}
	client, cfg := ng.Run(t)
	syTestWaitListener(t, cfg)

	// the stored profile is used by the Sy thresholds in place of the internal one
	var reply string
	if err := client.Call(context.Background(), utils.AdminSv1SetActionProfile,
		&utils.ActionProfileWithAPIOpts{
			ActionProfile: &utils.ActionProfile{
				Tenant: "cgrates.org",
				ID:     utils.MetaPublishEvent,
				Actions: []*utils.APAction{{
					ID:   "ACT_PROF_PUBLISH_EVENT",
					Type: utils.MetaPublishEvent,
					Opts: map[string]any{utils.MetaAgentConnIDs: []string{utils.MetaLocalHost}},
				}},
			},
		}, &reply); err != nil {
		t.Fatal(err)
	}

	diamClientSy, err := NewDiameterClient(cfg.DiameterAgentCfg().Listeners[0].Address, "Sy-CGR-DA",
		"cgrates.org", cfg.DiameterAgentCfg().VendorID,
		cfg.DiameterAgentCfg().ProductName, utils.DiameterFirmwareRevision,
		cfg.DiameterAgentCfg().DictionariesPath, cfg.DiameterAgentCfg().DictionariesAppendDefaults,
		cfg.DiameterAgentCfg().Listeners[0].Network)
	if err != nil {
		t.Fatal(err)
	}
	defer diamClientSy.Close()
	syOriginID := utils.UUIDSha1Prefix()
	slr := diam.NewRequest(diam.SpendingLimit, syAppID, nil)
	slr.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String(syOriginID))
	slr.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity("Sy-CGR-DA"))
	slr.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity("cgrates.org"))
	slr.NewAVP(avp.DestinationHost, avp.Mbit, 0, datatype.DiameterIdentity("CGR-DA-DH"))
	slr.NewAVP(avp.DestinationRealm, avp.Mbit, 0, datatype.DiameterIdentity("dr-cgrates.org"))
	slr.NewAVP(avp.AuthApplicationID, avp.Mbit, 0, datatype.Unsigned32(syAppID))
	slr.NewAVP(avp.SLRequestType, avp.Vbit, 10415, datatype.Enumerated(0))
	slr.NewAVP(avp.SubscriptionID, avp.Mbit, 0, &diam.GroupedAVP{
		AVP: []*diam.AVP{
			diam.NewAVP(avp.SubscriptionIDType, avp.Mbit, 0, datatype.Enumerated(0)),
			diam.NewAVP(avp.SubscriptionIDData, avp.Mbit, 0, datatype.UTF8String("1001")),
		}})
	sla, err := diamClientSy.RoundTrip(slr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if rc := diamSyResultCode(t, sla); rc != "2001" {
		t.Errorf("Result-Code=%s, want 2001", rc)
	}
	if status := diamSyPolicyCounterStatus(t, sla); status != "THD_NORMAL" {
		t.Errorf("Policy-Counter-Status=%s, want THD_NORMAL", status)
	}

	// setBalanceExpectSNR changes the data balance and answers the SNR reporting the new status
	setBalanceExpectSNR := func(t *testing.T, units, status string) {
		t.Helper()
		var actRply string
		if err := client.Call(context.Background(), utils.AccountSv1ActionSetBalance, &utils.ArgsActSetBalance{
			Tenant:    "cgrates.org",
			AccountID: "1001",
			Diktats:   []*utils.BalDiktat{{Path: "*balance.balance_data.Units", Value: units}},
			Reset:     true,
			APIOpts:   map[string]any{utils.MetaThresholds: true},
		}, &actRply); err != nil {
			t.Fatal(err)
		}
		snr := diamClientSy.ReceivedMessage(2 * time.Second)
		if snr == nil {
			t.Fatal("no SNR received")
		}
		if exp := fmt.Sprintf(diamSySNR, snr.Header, syOriginID, status, 24-12-len(status)); exp != snr.String() {
			t.Errorf("expected \n<%v>, \nreceived \n<%v>", exp, snr.String())
		}
		sna := snr.Answer(diam.Success)
		sna.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String(syOriginID))
		sna.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity("Sy-CGR-DA"))
		sna.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity("cgrates.org"))
		if err := diamClientSy.SendMessage(sna); err != nil {
			t.Fatal(err)
		}
	}
	setBalanceExpectSNR(t, "0", "THD_THROTTLE")
	setBalanceExpectSNR(t, "3072", "THD_NORMAL")

	str := diam.NewRequest(diam.SessionTermination, syAppID, nil)
	str.NewAVP(avp.SessionID, avp.Mbit, 0, datatype.UTF8String(syOriginID))
	str.NewAVP(avp.OriginHost, avp.Mbit, 0, datatype.DiameterIdentity("Sy-CGR-DA"))
	str.NewAVP(avp.OriginRealm, avp.Mbit, 0, datatype.DiameterIdentity("cgrates.org"))
	str.NewAVP(avp.DestinationHost, avp.Mbit, 0, datatype.DiameterIdentity("CGR-DA-DH"))
	str.NewAVP(avp.DestinationRealm, avp.Mbit, 0, datatype.DiameterIdentity("dr-cgrates.org"))
	str.NewAVP(avp.AuthApplicationID, avp.Mbit, 0, datatype.Unsigned32(syAppID))
	str.NewAVP(avp.TerminationCause, avp.Mbit, 0, datatype.Enumerated(1))
	sta, err := diamClientSy.RoundTrip(str, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if rc := diamSyResultCode(t, sta); rc != "2001" {
		t.Errorf("Result-Code=%s, want 2001", rc)
	}
}

// syTestWaitListener waits for DiameterAgent to accept connections on its first listener
func syTestWaitListener(t *testing.T, cfg *config.CGRConfig) {
	t.Helper()
	lstnr := cfg.DiameterAgentCfg().Listeners[0]
	engine.WaitFor(t, func() bool {
		conn, err := net.Dial(lstnr.Network, lstnr.Address)
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}, "DiameterAgent not listening", cfg.GeneralCfg().ConnectTimeout)
}
