package fuel

import "fmt"

type ProtocolMoveDayReceipt struct {
	OpID  string `json:"op_id"`
	From  string `json:"from"`
	To    string `json:"to"`
	Count int    `json:"count"`
}

func protocolMoveDayLine(day ProtocolMoveDayReceipt, pending bool) string {
	verb, end := "Moved", "."
	if pending {
		verb, end = "Move", "?"
	}
	noun := "items"
	if day.Count == 1 {
		noun = "item"
	}
	return fmt.Sprintf("%s %d %s from %s to %s%s", verb, day.Count, noun, dayLabel(day.From), dayLabel(day.To), end)
}
