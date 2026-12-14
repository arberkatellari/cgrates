// Copyright ITsysCOM GmbH
// SPDX-License-Identifier: AGPL-3.0-or-later

package actions

import (
	"context"

	"github.com/cgrates/cgrates/config"
	"github.com/cgrates/cgrates/engine"
	"github.com/cgrates/cgrates/utils"
)

// actPublishEvent sends the event to the agents (ie: DiameterAgent) through their *agents connections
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
	var agntConns []string
	if agntConns, err = engine.GetConnIDs(ctx, aL.config.ActionSCfg().Conns,
		utils.MetaAgents, aL.tnt, data, nil, aL.fltrS); err != nil {
		return
	}
	opts, _ := data[utils.MetaOpts].(map[string]any)
	if opts == nil {
		opts = make(map[string]any)
	}
	opts[utils.MetaEventSource] = utils.MetaActions
	var rply string // reply of the agent
	return aL.connMgr.Call(ctx, agntConns,
		utils.AgentV1PublishEvent, &utils.CGREvent{
			Tenant:  aL.tnt,
			ID:      utils.GenUUID(),
			Event:   ev,
			APIOpts: opts,
		}, &rply)
}
