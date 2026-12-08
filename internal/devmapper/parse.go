// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package devmapper

import (
	"strconv"
	"strings"
)

// targetType is the device-mapper target type of a thin pool.
const targetType = "thin-pool"

// The values of ThinPool.Mode.
const (
	modeRW             = "rw"
	modeRO             = "ro"
	modeOutOfDataSpace = "out_of_data_space"
	modeFail           = "fail"
)

// parseLines returns the state of a thin pool from the text of one line of
// "dmsetup table <name>" and one line of "dmsetup status <name>", for
// example:
//
//	0 204800 thin-pool 253:2 253:3 128 0 1 skip_block_zeroing
//	0 204800 thin-pool 1 19/1024 64/1600 - rw discard_passdown queue_if_no_space - 1024
//
// A line has the fields "<start> <length> <target type> <parameters>",
// without the device name. Space at the start and at the end of a line (for
// example the final space of dmsetup) is ignored.
//
// Text that is not the table and the status of one thin-pool target gives
// Mode "fail" and zero block counts, as the kernel status "Fail" does
// (docs/implementation-notes.md §5): a line that does not parse or has more
// than one target, a target type that is not "thin-pool", or a data block
// size of 0. DataBlockSectors is also 0 if the table line is not good.
// Control.ThinPool uses the same parser.
func parseLines(table, status string) ThinPool {
	// A line that does not parse has the type "": parse gives mode fail.
	tType, tParams, _ := splitLine(table)
	sType, sParams, _ := splitLine(status)
	return parse(tType, tParams, sType, sParams)
}

// parse is the parser that parseLines and Control.ThinPool share. Its arguments
// are the target type and the parameter text of the table and of the status.
// Data that is not from a thin pool gives Mode "fail".
func parse(tableType, table, statusType, status string) ThinPool {
	if tableType != targetType {
		return ThinPool{Mode: modeFail}
	}
	// Table: <metadata dev> <data dev> <data block size> <low water mark> [<features>].
	_, rest := nextField(table)
	_, rest = nextField(rest)
	field, _ := nextField(rest)
	blockSectors, err := strconv.ParseUint(field, 10, 64)
	if err != nil || blockSectors == 0 {
		return ThinPool{Mode: modeFail}
	}
	p, ok := parseStatus(status)
	if statusType != targetType || !ok {
		p = ThinPool{Mode: modeFail}
	}
	p.DataBlockSectors = blockSectors
	return p
}

// parseStatus parses the parameters of a thin-pool status line:
//
//	<transaction id> <used meta>/<total meta> <used data>/<total data> <held root> <mode> ...
//
// ok is false if the text does not parse, for example "Fail" or "Error".
func parseStatus(s string) (p ThinPool, ok bool) {
	id, rest := nextField(s)
	meta, rest := nextField(rest)
	data, rest := nextField(rest)
	held, rest := nextField(rest)
	mode, _ := nextField(rest)
	if !isUint(id) || (held != "-" && !isUint(held)) {
		return ThinPool{}, false
	}
	var okMeta, okData bool
	p.MetaUsed, p.MetaTotal, okMeta = parseRatio(meta)
	p.DataUsed, p.DataTotal, okData = parseRatio(data)
	if !okMeta || !okData {
		return ThinPool{}, false
	}
	switch mode {
	case modeRW, modeRO, modeOutOfDataSpace:
		p.Mode = mode
		return p, true
	}
	return ThinPool{}, false
}

// parseRatio parses "<used>/<total>".
func parseRatio(s string) (used, total uint64, ok bool) {
	a, b, found := strings.Cut(s, "/")
	if !found {
		return 0, 0, false
	}
	used, errA := strconv.ParseUint(a, 10, 64)
	total, errB := strconv.ParseUint(b, 10, 64)
	return used, total, errA == nil && errB == nil
}

// splitLine splits a dmsetup line "<start> <length> <target type>
// <parameters>" into the target type and the parameter text. ok is false if
// the line does not parse or has more than one line.
func splitLine(line string) (typ, params string, ok bool) {
	line = strings.TrimSpace(line)
	if strings.ContainsAny(line, "\r\n") {
		return "", "", false
	}
	start, rest := nextField(line)
	length, rest := nextField(rest)
	typ, params = nextField(rest)
	if !isUint(start) || !isUint(length) || typ == "" {
		return "", "", false
	}
	return typ, params, true
}

// nextField returns the first field of s, and the text after it. Fields are
// separated by spaces or tabs.
func nextField(s string) (field, rest string) {
	s = strings.TrimLeft(s, " \t")
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i], s[i:]
	}
	return s, ""
}

// isUint reports whether s is a decimal number that fits in a uint64.
func isUint(s string) bool {
	_, err := strconv.ParseUint(s, 10, 64)
	return err == nil
}
