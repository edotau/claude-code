// Package meter holds the usage, spend, budget, limit and context-window types shared by every layer.
//
// Money is exact: MicroUSD is an int64 count of millionths of a US dollar, so sums never drift.
package meter
