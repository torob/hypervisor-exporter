// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// storcliOutput is the part of "storcli64 /call show all J nolog" that the
// reader uses.
type storcliOutput struct {
	Controllers []struct {
		CommandStatus struct {
			Controller  storcliID `json:"Controller"`
			Status      string    `json:"Status"`
			Description string    `json:"Description"`
		} `json:"Command Status"`
		ResponseData *struct {
			Basics struct {
				Controller storcliID `json:"Controller"`
			} `json:"Basics"`
			Status struct {
				ControllerStatus *string `json:"Controller Status"`
			} `json:"Status"`
			VDList []struct {
				DGVD  string `json:"DG/VD"`
				State string `json:"State"`
			} `json:"VD LIST"`
			PDList []struct {
				EIDSlt string `json:"EID:Slt"`
				State  string `json:"State"`
			} `json:"PD LIST"`
			Cachevault []storcliState `json:"Cachevault_Info"`
			BBU        []storcliState `json:"BBU_Info"`
		} `json:"Response Data"`
	} `json:"Controllers"`
}

type storcliState struct {
	State string `json:"State"`
}

// storcliID is a controller number. storcli writes it as a JSON number or as
// a string.
type storcliID string

// UnmarshalJSON accepts a number or a string with a number. null leaves the
// value empty.
func (id *storcliID) UnmarshalJSON(b []byte) error {
	s := string(b)
	switch {
	case s == "null":
		return nil
	case strings.HasPrefix(s, `"`):
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
	}
	n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 32)
	if err != nil {
		return fmt.Errorf("controller number %.20s is not valid", b)
	}
	*id = storcliID(strconv.FormatUint(n, 10))
	return nil
}

// parseStorCLI parses the JSON output of "storcli64 /call show all J nolog".
// The order of the parts: for each controller, the controller, the battery
// (Cachevault_Info or BBU_Info), the virtual drives and the physical drives.
func parseStorCLI(out []byte) ([]part, error) {
	var doc storcliOutput
	if err := json.Unmarshal(bytes.TrimSpace(out), &doc); err != nil {
		return nil, fmt.Errorf("storcli: %w", err)
	}
	if len(doc.Controllers) == 0 {
		return nil, errors.New("storcli: no controller in the output")
	}
	var parts []part
	for i, c := range doc.Controllers {
		cs, rd := c.CommandStatus, c.ResponseData
		id := cs.Controller
		if id == "" && rd != nil {
			id = rd.Basics.Controller
		}
		if id == "" {
			return nil, fmt.Errorf("storcli: controller %d: no controller number", i)
		}
		ctrl := "c" + string(id)
		if cs.Status != "Success" {
			return nil, fmt.Errorf("storcli: %s: command status %q: %s", ctrl, cs.Status, cs.Description)
		}
		if rd == nil || rd.Status.ControllerStatus == nil {
			return nil, fmt.Errorf("storcli: %s: no controller status", ctrl)
		}
		parts = append(parts, part{compController, ctrl, *rd.Status.ControllerStatus})
		for _, b := range rd.Cachevault {
			parts = append(parts, part{compBattery, ctrl + "/battery", b.State})
		}
		for _, b := range rd.BBU {
			parts = append(parts, part{compBattery, ctrl + "/battery", b.State})
		}
		for _, v := range rd.VDList {
			_, vd, ok := strings.Cut(v.DGVD, "/")
			vd = strings.TrimSpace(vd)
			if !ok || vd == "" {
				return nil, fmt.Errorf("storcli: %s: virtual drive %.20q does not parse", ctrl, v.DGVD)
			}
			parts = append(parts, part{compLogical, ctrl + "/v" + vd, v.State})
		}
		for _, p := range rd.PDList {
			eid, slot, ok := strings.Cut(p.EIDSlt, ":")
			eid, slot = strings.TrimSpace(eid), strings.TrimSpace(slot)
			if !ok || slot == "" {
				return nil, fmt.Errorf("storcli: %s: physical drive %.20q does not parse", ctrl, p.EIDSlt)
			}
			name := ctrl + "/e" + eid + "/s" + slot
			if eid == "" {
				name = ctrl + "/s" + slot // A drive without an enclosure, as storcli /c0/s4.
			}
			parts = append(parts, part{compPhysical, name, p.State})
		}
	}
	return parts, nil
}
