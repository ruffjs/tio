package shadow

import (
	"encoding/json/v2"
	"time"

	"github.com/pkg/errors"
	"gorm.io/datatypes"
	"ruff.io/tio/pkg/model"
)

type Entity struct {
	ThingId  string         `gorm:"primaryKey;size:64"`
	Desired  datatypes.JSON `json:"desired"`
	Reported datatypes.JSON `json:"-"`
	Metadata datatypes.JSON `json:"-"`
	Tags     datatypes.JSON `gorm:"tags" json:"-"`
	Version  int64          `json:"version"`

	UpdatedAt time.Time `gorm:"autoUpdateTime" json:"updatedAt"`
	CreatedAt time.Time `gorm:"autoCreateTime" json:"createdAt"`

	ConnStatus ConnStatusEntity `gorm:"foreignKey:thing_id;constraint:OnDelete:CASCADE" json:"connStatus"`
}

func (t Entity) TableName() string {
	return "shadow"
}

func marshalTags(tags TagsValue) (datatypes.JSON, error) {
	t, err := json.Marshal(tags, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		return nil, model.ErrShadowFormat
	}
	return t, nil
}

func toEntity(s Shadow) (Entity, error) {
	r, err := json.Marshal(s.State.Reported, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		return Entity{}, model.ErrShadowFormat
	}
	d, err := json.Marshal(s.State.Desired, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		return Entity{}, model.ErrShadowFormat
	}
	m, err := json.Marshal(s.Metadata, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		return Entity{}, model.ErrShadowFormat
	}
	t, err := marshalTags(s.Tags)
	if err != nil {
		return Entity{}, err
	}

	return Entity{
		Version:   s.Version,
		ThingId:   s.ThingId,
		Desired:   d,
		Reported:  r,
		Metadata:  m,
		Tags:      t,
		CreatedAt: s.CreatedAt,
	}, nil
}

func toShadow(en Entity) (Shadow, error) {
	var d StateValue
	var r StateValue
	var m Metadata
	var t TagsValue
	if en.Desired != nil {
		err := json.Unmarshal(en.Desired, &d)
		if err != nil {
			return Shadow{}, errors.Wrap(err, "unmarshal desired field")
		}
	}
	if en.Reported != nil {
		err := json.Unmarshal(en.Reported, &r)
		if err != nil {
			return Shadow{}, errors.Wrap(err, "unmarshal reported field")
		}
	}
	if en.Metadata != nil {
		err := json.Unmarshal(en.Metadata, &m)
		if err != nil {
			return Shadow{}, errors.Wrap(err, "unmarshal metadata field")
		}
	}
	if en.Tags != nil {
		err := json.Unmarshal(en.Tags, &t)
		if err != nil {
			return Shadow{}, errors.Wrap(err, "unmarshal tags field")
		}
	}

	return Shadow{
		Version:   en.Version,
		ThingId:   en.ThingId,
		State:     StateDR{Desired: d, Reported: r},
		Metadata:  m,
		Tags:      t,
		CreatedAt: en.CreatedAt,
		UpdatedAt: en.UpdatedAt,
	}, nil
}

// ConnStatusEntity for saving connectivity info
type ConnStatusEntity struct {
	ThingId          string     `gorm:"primaryKey;size:64"`
	Connected        bool       `gorm:"not null; default:0"`
	ConnectedAt      *time.Time `gorm:"precision:6"`
	DisconnectedAt   *time.Time `gorm:"precision:6"`
	DisconnectReason string     `gorm:"default:'';"`
	RemoteAddr       string     `gorm:"default:'';"`
	PresenceEpoch    int64      `gorm:"not null;default:0" json:"-"`
	PresenceRevision uint64     `gorm:"not null;default:0" json:"-"`
	UpdatedAt        time.Time  `gorm:"autoUpdateTime;not null;" json:"updatedAt"`
}

func (t ConnStatusEntity) TableName() string {
	return "conn_status"
}
