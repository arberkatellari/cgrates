// Copyright ITsysCOM GmbH
// SPDX-License-Identifier: AGPL-3.0-or-later

package actions

import (
	"context"
	"fmt"

	"github.com/cgrates/cgrates/config"
	"github.com/cgrates/cgrates/engine"
	"github.com/cgrates/cgrates/utils"
)

// actPublishEvent sends the event to the agents (ie: DiameterAgent)
type actPublishEvent struct {
	tnt     string
	config  *config.CGRConfig
	connMgr *engine.ConnManager
	fltrS   *engine.FilterS
	aCfg    *utils.APAction
}

func (aL *actPublishEvent) id() string {
	return aL.aCfg.ID
}

func (aL *actPublishEvent) cfg() *utils.APAction {
	return aL.aCfg
}

// execute implements actioner interface
func (aL *actPublishEvent) execute(ctx context.Context, data utils.MapStorage, _ string) (err error) {
	ev, _ := data[utils.MetaReq].(map[string]any)
	if len(ev) == 0 {
		return utils.NewErrMandatoryIeMissing(utils.MetaReq)
	}
	opts, _ := data[utils.MetaOpts].(map[string]any)
	if opts == nil {
		opts = make(map[string]any)
	}
	opts[utils.MetaEventSource] = utils.MetaActions
	cgrEv := &utils.CGREvent{
		Tenant:  aL.tnt,
		ID:      utils.GenUUID(),
		Event:   ev,
		APIOpts: opts,
	}
	var rply string
	var actConns []string // connections set within the action options, tried before the ActionS ones
	if actConns, err = utils.IfaceAsStringSlice(aL.aCfg.Opts[utils.MetaAgentConnIDs]); err != nil {
		return
	}
	var actErr error // error of publishing on the connections of the action
	if len(actConns) != 0 {
		if actErr = aL.connMgr.Call(ctx, actConns,
			utils.AgentV1PublishEvent, cgrEv, &rply); actErr == nil {
			return
		}
	}
	var agntConns []string
	if agntConns, err = engine.GetConnIDs(ctx, aL.config.ActionSCfg().Conns,
		utils.MetaAgents, aL.tnt, data, nil, aL.fltrS); err != nil {
		return
	}
	if actErr != nil {
		if len(agntConns) == 0 {
			return actErr
		}
		utils.Logger.Warning(fmt.Sprintf("<%s> action <%s> failed publishing the event on connections %v: %s, using the %s connections",
			utils.ActionS, aL.aCfg.ID, actConns, actErr, utils.MetaAgents))
	}
	return aL.connMgr.Call(ctx, agntConns,
		utils.AgentV1PublishEvent, cgrEv, &rply)
}
