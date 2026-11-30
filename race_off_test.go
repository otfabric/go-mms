// SPDX-License-Identifier: MIT

//go:build !race

package mms

// raceEnabled skips allocation budgets, which the race detector changes.
const raceEnabled = false
