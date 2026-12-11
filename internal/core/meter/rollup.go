package meter

import "time"

// DayLayout formats RollupKey.Day.
const DayLayout = "2006-01-02"

// RollupKey groups usage rows into one roll-up line.
type RollupKey struct {
	Day      string  `json:"day"` // YYYY-MM-DD in the ledger's zone
	Agent    string  `json:"agent,omitempty"`
	Provider string  `json:"provider"`
	Profile  string  `json:"profile"`
	Model    string  `json:"model"`
	Billing  Billing `json:"billing"`
}

// Key returns the roll-up key of r, its day taken in loc (UTC when loc is nil).
func (r UsageRow) Key(loc *time.Location) RollupKey {
	if loc == nil {
		loc = time.UTC
	}
	ts := r.Timestamp.In(loc)
	y, m, d := ts.Date()
	var day string
	if y >= 0 && y <= 9999 {
		var buf [10]byte
		buf[0] = byte('0' + y/1000)
		buf[1] = byte('0' + (y/100)%10)
		buf[2] = byte('0' + (y/10)%10)
		buf[3] = byte('0' + y%10)
		buf[4] = '-'
		buf[5] = byte('0' + int(m)/10)
		buf[6] = byte('0' + int(m)%10)
		buf[7] = '-'
		buf[8] = byte('0' + d/10)
		buf[9] = byte('0' + d%10)
		day = string(buf[:])
	} else {
		day = ts.Format(DayLayout)
	}
	return RollupKey{
		Day:      day,
		Agent:    r.Agent,
		Provider: r.Provider,
		Profile:  r.Profile,
		Model:    r.Model,
		Billing:  r.Billing,
	}
}

// Rollup is the computed sum of the rows under one key; it is never stored above the dispatch.
type Rollup struct {
	Key     RollupKey `json:"key"`
	Usage   Usage     `json:"usage"`
	Spend   Spend     `json:"spend"`
	FirstAt time.Time `json:"first_at,omitzero"`
	LastAt  time.Time `json:"last_at,omitzero"`
}

// AddRow returns the roll-up with r folded in; the receiver is unchanged and the key is not checked.
func (ru Rollup) AddRow(r UsageRow) Rollup {
	out := ru
	out.Usage = ru.Usage.Add(r.Usage)
	out.Spend = ru.Spend.Add(r.Spend)
	if r.Timestamp.IsZero() {
		return out
	}
	if out.FirstAt.IsZero() || r.Timestamp.Before(out.FirstAt) {
		out.FirstAt = r.Timestamp
	}
	if r.Timestamp.After(out.LastAt) {
		out.LastAt = r.Timestamp
	}
	return out
}
