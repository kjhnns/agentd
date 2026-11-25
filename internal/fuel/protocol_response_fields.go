package fuel

import "encoding/json"

// Optional protocol fields travel with the durable response blocks on replay.
func protocolResponseFields(blocks []Block) (string, *ProtocolConfirmBlock) {
	var revert string
	var confirm *ProtocolConfirmBlock
	for _, b := range blocks {
		if b.Type == "confirm" {
			raw, _ := json.Marshal(b)
			var c ProtocolConfirmBlock
			if json.Unmarshal(raw, &c) == nil {
				confirm = &c
			}
		}
		if id, ok := b.Data.(protocolRevertID); ok {
			revert = string(id)
		}
	}
	return revert, confirm
}
func (r LogResponse) MarshalJSON() ([]byte, error) {
	type plain LogResponse
	id, confirm := protocolResponseFields(r.Blocks)
	return json.Marshal(struct {
		plain
		RevertTurnID string                `json:"revert_turn_id,omitempty"`
		Confirm      *ProtocolConfirmBlock `json:"confirm,omitempty"`
	}{plain(r), id, confirm})
}
func (r entryResponse) MarshalJSON() ([]byte, error) {
	type plain entryResponse
	id, confirm := protocolResponseFields(r.Blocks)
	return json.Marshal(struct {
		plain
		RevertTurnID string                `json:"revert_turn_id,omitempty"`
		Confirm      *ProtocolConfirmBlock `json:"confirm,omitempty"`
	}{plain(r), id, confirm})
}

type protocolRevertID string

func protocolAttachRevert(blocks []Block, id string) {
	for i := range blocks {
		if blocks[i].Type == "text" && blocks[i].Data == nil {
			blocks[i].Data = protocolRevertID(id)
			return
		}
	}
}
func (r *LogResponse) UnmarshalJSON(raw []byte) error {
	type plain LogResponse
	var wire struct {
		plain
		RevertTurnID string `json:"revert_turn_id"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	*r = LogResponse(wire.plain)
	if wire.RevertTurnID != "" {
		protocolAttachRevert(r.Blocks, wire.RevertTurnID)
	}
	return nil
}
func (r *entryResponse) UnmarshalJSON(raw []byte) error {
	type plain entryResponse
	var wire struct {
		plain
		RevertTurnID string `json:"revert_turn_id"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	*r = entryResponse(wire.plain)
	if wire.RevertTurnID != "" {
		protocolAttachRevert(r.Blocks, wire.RevertTurnID)
	}
	return nil
}
