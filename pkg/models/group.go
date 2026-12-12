// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package models

const MaxGroupId = 9999

type Group struct {
	Id      int            `json:"id"`
	Servers []*GroupServer `json:"servers"`

	Promoting struct {
		RunID   string `json:"candidate_run_id,omitempty"`
		MaxDown int    `json:"max_down,omitempty"`
		ReplID  string `json:"repl_id,omitempty"`

		Index int    `json:"index,omitempty"`
		State string `json:"state,omitempty"`
	} `json:"promoting"`

	PitrJobID string `json:"pitr_job_id,omitempty"`
	OutOfSync bool   `json:"out_of_sync"`
}

type GroupServer struct {
	Addr       string `json:"server"`
	DataCenter string `json:"datacenter"`

	Action struct {
		PreviousMaster string `json:"previous_master,omitempty"`
		ReplID         string `json:"repl_id,omitempty"`
		MasterRunID    string `json:"master_run_id,omitempty"`
		Index          int    `json:"index,omitempty"`
		State          string `json:"state,omitempty"`
	} `json:"action"`

	ReplicaGroup bool `json:"replica_group"`
}

func (g *Group) Encode() []byte {
	return jsonEncode(g)
}
