package aphotos

import (
	"encoding/json"
	"strings"
	"time"
)

type NodeKind string

const (
	NodeKindFile             NodeKind = "FILE"
	NodeKindFolder           NodeKind = "FOLDER"
	NodeKindVisualCollection NodeKind = "VISUAL_COLLECTION"
)

type NodeStatus string

const (
	NodeStatusAvailable NodeStatus = "AVAILABLE"
	NodeStatusTrash     NodeStatus = "TRASH"
)

type Node struct {
	ID                string              `json:"id"`
	Name              string              `json:"name"`
	Kind              NodeKind            `json:"kind"`
	Status            NodeStatus          `json:"status"`
	OwnerID           string              `json:"ownerId"`
	IsRoot            bool                `json:"isRoot"`
	Parents           []string            `json:"parents"`
	ParentMap         map[string][]string `json:"parentMap,omitempty"`
	CreatedDate       time.Time           `json:"createdDate"`
	ModifiedDate      time.Time           `json:"modifiedDate"`
	ContentProperties *ContentProperties  `json:"contentProperties,omitempty"`
	Settings          *NodeSettings       `json:"settings,omitempty"`
	Raw               json.RawMessage     `json:"-"`
}

type Album = Node

type Folder = Node

type NodeSettings struct {
	Favorite bool `json:"favorite"`
	Hidden   bool `json:"hidden"`
}

type ContentProperties struct {
	Version     int              `json:"version,omitempty"`
	Size        int64            `json:"size,omitempty"`
	MD5         string           `json:"md5,omitempty"`
	ContentType string           `json:"contentType,omitempty"`
	Extension   string           `json:"extension,omitempty"`
	ContentDate time.Time        `json:"contentDate"`
	Image       *ImageProperties `json:"image,omitempty"`
	Video       *VideoProperties `json:"video,omitempty"`
}

type ImageProperties struct {
	Width             int       `json:"width,omitempty"`
	Height            int       `json:"height,omitempty"`
	Make              string    `json:"make,omitempty"`
	Model             string    `json:"model,omitempty"`
	ISO               int       `json:"iso,omitempty"`
	ApertureValue     string    `json:"apertureValue,omitempty"`
	FocalLength       string    `json:"focalLength,omitempty"`
	ExposureTime      string    `json:"exposureTime,omitempty"`
	DateTime          time.Time `json:"dateTime"`
	DateTimeOriginal  time.Time `json:"dateTimeOriginal"`
	DateTimeDigitized time.Time `json:"dateTimeDigitized"`
	Location          string    `json:"location,omitempty"`
}

type VideoProperties struct {
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	Duration   float64 `json:"duration,omitempty"`
	VideoCodec string  `json:"videoCodec,omitempty"`
	AudioCodec string  `json:"audioCodec,omitempty"`
	FrameRate  float64 `json:"frameRate,omitempty"`
	Bitrate    int64   `json:"bitrate,omitempty"`
}

// UnmarshalJSON tolerates the numeric forms the service actually returns.
// Amazon encodes bitrate as a JSON float (for example 22368.0) while the
// documented shape is an integer; a plain int64 field rejects the whole node
// and hides the video from every caller.
func (vp *VideoProperties) UnmarshalJSON(data []byte) error {
	type rawVP struct {
		Width      int             `json:"width,omitempty"`
		Height     int             `json:"height,omitempty"`
		Duration   float64         `json:"duration,omitempty"`
		VideoCodec string          `json:"videoCodec,omitempty"`
		AudioCodec string          `json:"audioCodec,omitempty"`
		FrameRate  float64         `json:"frameRate,omitempty"`
		Bitrate    json.RawMessage `json:"bitrate,omitempty"`
	}
	var aux rawVP
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	var bitrate flexInt64
	if err := bitrate.UnmarshalJSON(aux.Bitrate); err != nil {
		return err
	}
	vp.Width = aux.Width
	vp.Height = aux.Height
	vp.Duration = aux.Duration
	vp.VideoCodec = aux.VideoCodec
	vp.AudioCodec = aux.AudioCodec
	vp.FrameRate = aux.FrameRate
	vp.Bitrate = int64(bitrate)
	return nil
}

func (n *Node) UnmarshalJSON(data []byte) error {
	decoded, err := decodeNodeValue(data, true, nil)
	if err != nil {
		return err
	}
	*n = decoded
	return nil
}

func (cp *ContentProperties) UnmarshalJSON(data []byte) error {
	type rawCP struct {
		Version     int              `json:"version,omitempty"`
		Size        flexInt64        `json:"size,omitempty"`
		MD5         string           `json:"md5,omitempty"`
		ContentType string           `json:"contentType,omitempty"`
		Extension   string           `json:"extension,omitempty"`
		ContentDate string           `json:"contentDate,omitempty"`
		Image       *ImageProperties `json:"image,omitempty"`
		Video       *VideoProperties `json:"video,omitempty"`
	}
	var aux rawCP
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	cp.Version = aux.Version
	cp.Size = int64(aux.Size)
	cp.MD5 = aux.MD5
	cp.ContentType = aux.ContentType
	cp.Extension = aux.Extension
	cp.ContentDate = parseOptionalUTCTime(aux.ContentDate)
	cp.Image = aux.Image
	cp.Video = aux.Video
	return nil
}

func (ip *ImageProperties) UnmarshalJSON(data []byte) error {
	type rawIP struct {
		Width             int    `json:"width,omitempty"`
		Height            int    `json:"height,omitempty"`
		Make              string `json:"make,omitempty"`
		Model             string `json:"model,omitempty"`
		ISO               int    `json:"iso,omitempty"`
		ApertureValue     string `json:"apertureValue,omitempty"`
		FocalLength       string `json:"focalLength,omitempty"`
		ExposureTime      string `json:"exposureTime,omitempty"`
		DateTime          string `json:"dateTime,omitempty"`
		DateTimeOriginal  string `json:"dateTimeOriginal,omitempty"`
		DateTimeDigitized string `json:"dateTimeDigitized,omitempty"`
		Location          string `json:"location,omitempty"`
	}
	var aux rawIP
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	ip.Width = aux.Width
	ip.Height = aux.Height
	ip.Make = aux.Make
	ip.Model = aux.Model
	ip.ISO = aux.ISO
	ip.ApertureValue = aux.ApertureValue
	ip.FocalLength = aux.FocalLength
	ip.ExposureTime = aux.ExposureTime
	ip.DateTime = parseOptionalUTCTime(aux.DateTime)
	ip.DateTimeOriginal = parseOptionalUTCTime(aux.DateTimeOriginal)
	ip.DateTimeDigitized = parseOptionalUTCTime(aux.DateTimeDigitized)
	ip.Location = aux.Location
	return nil
}

var optionalUTCTimeLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05.000Z0700", "2006-01-02T15:04:05"}

func parseOptionalUTCTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, ok := parseRFC3339Fast(s); ok {
		return t
	}
	for _, layout := range optionalUTCTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func parseRFC3339Fast(s string) (time.Time, bool) {
	if len(s) < len("2006-01-02T15:04:05Z") || len(s) > len("2006-01-02T15:04:05.999999999Z07:00") {
		return time.Time{}, false
	}
	digit := func(i int) (int, bool) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		return int(s[i] - '0'), true
	}
	two := func(i int) (int, bool) {
		a, ok := digit(i)
		if !ok {
			return 0, false
		}
		b, ok := digit(i + 1)
		return a*10 + b, ok
	}
	four := func(i int) (int, bool) {
		a, ok := two(i)
		if !ok {
			return 0, false
		}
		b, ok := two(i + 2)
		return a*100 + b, ok
	}
	if s[4] != '-' || s[7] != '-' || s[10] != 'T' || s[13] != ':' || s[16] != ':' {
		return time.Time{}, false
	}
	year, ok := four(0)
	if !ok {
		return time.Time{}, false
	}
	month, ok := two(5)
	if !ok {
		return time.Time{}, false
	}
	day, ok := two(8)
	if !ok {
		return time.Time{}, false
	}
	hour, ok := two(11)
	if !ok {
		return time.Time{}, false
	}
	minute, ok := two(14)
	if !ok {
		return time.Time{}, false
	}
	second, ok := two(17)
	if !ok || month < 1 || month > 12 || day < 1 || hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	daysInMonth := [...]int{0, 31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}[month]
	if month == 2 && (year%400 == 0 || (year%4 == 0 && year%100 != 0)) {
		daysInMonth = 29
	}
	if day > daysInMonth {
		return time.Time{}, false
	}
	pos := 19
	nsec := 0
	if pos < len(s) && s[pos] == '.' {
		pos++
		start := pos
		value := 0
		for pos < len(s) && s[pos] >= '0' && s[pos] <= '9' {
			if pos-start < 9 {
				value = value*10 + int(s[pos]-'0')
			}
			pos++
		}
		if pos == start {
			return time.Time{}, false
		}
		for digits := min(pos-start, 9); digits < 9; digits++ {
			value *= 10
		}
		nsec = value
	}
	if pos >= len(s) {
		return time.Time{}, false
	}
	offset := 0
	switch s[pos] {
	case 'Z':
		pos++
	case '+', '-':
		sign := 1
		if s[pos] == '-' {
			sign = -1
		}
		pos++
		if len(s)-pos != 5 && len(s)-pos != 6 {
			return time.Time{}, false
		}
		zh, ok := two(pos)
		if !ok {
			return time.Time{}, false
		}
		pos += 2
		if pos < len(s) && s[pos] == ':' {
			pos++
		}
		zm, ok := two(pos)
		if !ok || zh > 23 || zm > 59 {
			return time.Time{}, false
		}
		pos += 2
		offset = sign * (zh*3600 + zm*60)
	default:
		return time.Time{}, false
	}
	if pos != len(s) {
		return time.Time{}, false
	}
	t := time.Date(year, time.Month(month), day, hour, minute, second, nsec, time.UTC)
	if offset != 0 {
		t = t.Add(-time.Duration(offset) * time.Second)
	}
	return t.UTC(), true
}
