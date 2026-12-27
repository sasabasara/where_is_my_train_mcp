package feeds

import (
	"encoding/json"
	"errors"
	"fmt"
)

// The MTA JSON feeds, typed. The structs list the fields the server reads
// today; to read another one, add a field with the feed's key as its json tag.
//
// Shape rules, chosen so that the TypeScript reads port one to one:
//
//   - A leaf (string, number) is a Value: it remembers whether the key was
//     absent, null, a string or a number. See Value for the reads.
//   - A nested object the TypeScript read with `?.` or `?? {}` is a plain
//     struct: absent and null both leave it zero, and every Value in it is
//     then absent, which is what the TypeScript saw.
//   - A nested object whose presence the TypeScript tested is a pointer.
//   - An array read with `?? []` is a slice; absent and null leave it nil.
//
// The values returned by the Fetch functions are cached and shared between
// callers: read-only.

// AlertFeed is the JSON flavour of the subway alerts feed
// (camsys/subway-alerts.json): GTFS-realtime alerts with the MTA "Mercury"
// extension already decoded under "transit_realtime.mercury_*" keys.
type AlertFeed struct {
	// Entity is never nil: a feed without an entity array is rejected.
	Entity []AlertEntity
}

// AlertEntity is one feed entity.
type AlertEntity struct {
	ID Value `json:"id"`
	// Alert is nil when the entity has no alert (absent or null); the
	// TypeScript skipped such entities.
	Alert *Alert `json:"alert"`
}

// Alert is entity.alert.
type Alert struct {
	ActivePeriod    []AlertPeriod   `json:"active_period"`
	InformedEntity  []AlertSelector `json:"informed_entity"`
	HeaderText      AlertText       `json:"header_text"`
	DescriptionText AlertText       `json:"description_text"`
	// Mercury is alert['transit_realtime.mercury_alert'] ?? {}.
	Mercury MercuryAlert `json:"transit_realtime.mercury_alert"`
}

// AlertPeriod is one active_period entry. Start and End are Unix seconds (JSON
// numbers in today's feed); End is absent for an open-ended period.
type AlertPeriod struct {
	Start Value `json:"start"`
	End   Value `json:"end"`
}

// AlertSelector is one informed_entity entry.
type AlertSelector struct {
	RouteID Value `json:"route_id"`
	StopID  Value `json:"stop_id"`
	// Mercury is ie['transit_realtime.mercury_entity_selector'].
	Mercury MercurySelector `json:"transit_realtime.mercury_entity_selector"`
}

// MercurySelector carries the Mercury priority: sort_order is
// "MTASBWY:<route>:<priority>", e.g. "MTASBWY:6:26".
type MercurySelector struct {
	SortOrder Value `json:"sort_order"`
}

// AlertText is a GTFS-realtime TranslatedString (header_text, description_text).
type AlertText struct {
	Translation []AlertTranslation `json:"translation"`
}

// AlertTranslation is one translation; Language is "en" or "en-html".
type AlertTranslation struct {
	Text     Value `json:"text"`
	Language Value `json:"language"`
}

// MercuryAlert is the Mercury extension of an alert.
type MercuryAlert struct {
	// AlertType is the MTA's label, e.g. "Delays" or "Planned - Part Suspended".
	AlertType Value `json:"alert_type"`
	// UpdatedAt is Unix seconds.
	UpdatedAt Value `json:"updated_at"`
}

// EquipmentOutage is one row of the elevator/escalator outage feed
// (nyct/nyct_ene.json), current and upcoming outages mixed.
type EquipmentOutage struct {
	Station       Value `json:"station"`
	TrainNo       Value `json:"trainno"`       // lines, e.g. "A/C/B/D"
	Equipment     Value `json:"equipment"`     // equipment ID, e.g. "EL143"
	EquipmentType Value `json:"equipmenttype"` // "EL" or "ES"
	Serving       Value `json:"serving"`
	ADA           Value `json:"ADA"`        // "Y" or "N"
	OutageDate    Value `json:"outagedate"` // "MM/DD/YYYY hh:mm:ss PM", New York time
	// EstimatedReturnToService has the same format as OutageDate.
	EstimatedReturnToService Value `json:"estimatedreturntoservice"`
	Reason                   Value `json:"reason"`
	IsUpcomingOutage         Value `json:"isupcomingoutage"` // "Y" or "N"
}

// Equipment is one row of the elevator/escalator inventory
// (nyct/nyct_ene_equipments.json).
type Equipment struct {
	Station          Value `json:"station"`
	TrainNo          Value `json:"trainno"`
	EquipmentNo      Value `json:"equipmentno"`   // matches EquipmentOutage.Equipment
	EquipmentType    Value `json:"equipmenttype"` // "EL" or "ES"
	IsActive         Value `json:"isactive"`      // "Y" or "N"
	AlternativeRoute Value `json:"alternativeroute"`
}

// decodeAlerts parses the alerts feed. It fails with a *json.SyntaxError when
// the body is not JSON (the TypeScript res.json() threw), and with "Invalid
// alerts feed structure" when it is JSON without an entity array.
//
// One thing is stricter than the TypeScript, which kept any payload that had
// an entity array: a nested field of the wrong JSON type (say, active_period
// as an object) is rejected here. The TypeScript threw later, when a tool
// read that field; either way the tool answers "temporarily unavailable".
func decodeAlerts(body []byte) (*AlertFeed, error) {
	var data struct {
		Entity *[]AlertEntity `json:"entity"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, structureError("Invalid alerts feed structure", err)
	}
	if data.Entity == nil {
		return nil, errors.New("Invalid alerts feed structure")
	}
	return &AlertFeed{Entity: *data.Entity}, nil
}

// decodeRows parses a feed that is a JSON array of rows; invalid is the error
// for anything else (Array.isArray(data) was false). The result is never nil.
func decodeRows[T any](body []byte, invalid string) ([]T, error) {
	var rows []T
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, structureError(invalid, err)
	}
	if rows == nil {
		return nil, errors.New(invalid)
	}
	return rows, nil
}

// structureError keeps a JSON syntax error as it is and reports everything
// else (valid JSON of the wrong shape) under the TypeScript's message.
func structureError(invalid string, err error) error {
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return err
	}
	return fmt.Errorf("%s: %w", invalid, err)
}
