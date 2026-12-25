package aphotos

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var nodeJSONOptions = []jsontext.Options{
	jsontext.AllowDuplicateNames(true),
	jsontext.AllowInvalidUTF8(true),
}

func (resp *nodesListResponse) UnmarshalJSON(data []byte) error {
	return decodeNodesListResponse(data, resp)
}

func decodeNodesListResponse(data []byte, resp *nodesListResponse) error {
	return decodeNodesListResponseMode(data, resp, true)
}

func decodeNodesListResponseMode(data []byte, resp *nodesListResponse, hybrid bool) error {
	d := jsontext.NewDecoder(bytes.NewReader(data), nodeJSONOptions...)
	if d.PeekKind() == jsontext.KindNull {
		if _, err := d.ReadToken(); err != nil {
			return err
		}
		return finishJSONDecode(d)
	}
	tok, err := d.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() != jsontext.KindBeginObject {
		return fmt.Errorf("expected object, got %s", tok.Kind())
	}

	var count *int
	var decodedNodes []Node
	dataSeen := false
	var aggregations json.RawMessage
	for d.PeekKind() != jsontext.KindEndObject {
		keyToken, err := d.ReadToken()
		if err != nil {
			return err
		}
		if keyToken.Kind() != jsontext.KindString {
			return fmt.Errorf("expected object name, got %s", keyToken.Kind())
		}
		switch strings.ToLower(keyToken.String()) {
		case "count":
			v, isNull, err := readOptionalInt(d)
			if err != nil {
				return err
			}
			if isNull {
				count = nil
			} else {
				count = &v
			}
		case "data":
			if d.PeekKind() == jsontext.KindNull {
				if _, err := d.ReadToken(); err != nil {
					return err
				}
				dataSeen = false
				decodedNodes = nil
			} else {
				if hybrid {
					nodes, done, hybridErr := readNodeArrayHybrid(d, data)
					if hybridErr != nil {
						return hybridErr
					}
					if done {
						resp.Count = count
						resp.Aggregations = aggregations
						resp.Data = nodes
						return nil
					}
					return decodeNodesListResponseMode(data, resp, false)
				}
				decodedNodes, err = readNodeArrayTokens(d, data)
				if err != nil {
					return err
				}
				dataSeen = true
			}
		case "aggregations":
			v, err := d.ReadValue()
			if err != nil {
				return err
			}
			aggregations = v.Clone()
		default:
			if err := d.SkipValue(); err != nil {
				return err
			}
		}
	}
	if _, err := d.ReadToken(); err != nil {
		return err
	}
	if err := finishJSONDecode(d); err != nil {
		return err
	}

	resp.Count = count
	resp.Aggregations = aggregations
	if !dataSeen {
		resp.Data = nil
		return nil
	}
	resp.Data = decodedNodes
	return nil
}

func decodeNodeValue(data []byte, validate bool, intern *stringInterner) (Node, error) {
	if validate && !jsontext.Value(data).IsValid(nodeJSONOptions...) {
		return Node{}, errors.New("invalid node JSON")
	}
	var node Node
	s := jsonScanner{data: data, intern: intern}
	if err := scanNode(&s, &node); err != nil {
		return Node{}, err
	}
	if s.remaining() != 0 {
		return Node{}, errors.New("unexpected trailing JSON data")
	}
	node.Raw = append(json.RawMessage(nil), data...)
	return node, nil
}

type jsonScanner struct {
	data   []byte
	pos    int
	intern *stringInterner
}

func (s *jsonScanner) remaining() int {
	s.skipWhitespace()
	return len(s.data) - s.pos
}

func (s *jsonScanner) skipWhitespace() {
	for s.pos < len(s.data) {
		switch s.data[s.pos] {
		case ' ', '\t', '\n', '\r':
			s.pos++
		default:
			return
		}
	}
}

func (s *jsonScanner) consume(c byte) bool {
	if s.pos < len(s.data) && s.data[s.pos] == c {
		s.pos++
		return true
	}
	s.skipWhitespace()
	if s.pos < len(s.data) && s.data[s.pos] == c {
		s.pos++
		return true
	}
	return false
}

func (s *jsonScanner) expect(c byte) error {
	if !s.consume(c) {
		return fmt.Errorf("expected %q at offset %d", c, s.pos)
	}
	return nil
}

func (s *jsonScanner) consumeNull() bool {
	if len(s.data)-s.pos >= 4 && s.data[s.pos] == 'n' && s.data[s.pos+1] == 'u' && s.data[s.pos+2] == 'l' && s.data[s.pos+3] == 'l' {
		s.pos += 4
		return true
	}
	return false
}

func (s *jsonScanner) beginObject() error {
	return s.expect('{')
}

func (s *jsonScanner) nextObjectKey() (key []byte, ok bool, err error) {
	s.skipWhitespace()
	if s.pos < len(s.data) && s.data[s.pos] == '}' {
		s.pos++
		return nil, false, nil
	}
	if s.pos < len(s.data) && s.data[s.pos] == ',' {
		s.pos++
		s.skipWhitespace()
	}
	key, err = s.readRawString()
	if err != nil {
		return nil, false, err
	}
	if bytes.ContainsRune(key, '\\') {
		decoded, decErr := decodeJSONString(key)
		if decErr != nil {
			return nil, false, decErr
		}
		key = []byte(decoded)
	}
	s.skipWhitespace()
	if s.pos >= len(s.data) || s.data[s.pos] != ':' {
		return nil, false, fmt.Errorf("expected ':' at offset %d", s.pos)
	}
	s.pos++
	s.skipWhitespace()
	return key, true, nil
}

func (s *jsonScanner) readRawString() ([]byte, error) {
	if s.pos >= len(s.data) || s.data[s.pos] != '"' {
		return nil, fmt.Errorf("expected string at offset %d", s.pos)
	}
	s.pos++
	start := s.pos
	fastEnd := min(start+24, len(s.data))
	escaped := false
	for i := start; i < fastEnd; i++ {
		c := s.data[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			s.pos = i + 1
			return s.data[start:i], nil
		}
	}
	search := fastEnd
	for {
		quote := bytes.IndexByte(s.data[search:], '"')
		if quote < 0 {
			return nil, fmt.Errorf("unterminated string at offset %d", start)
		}
		end := search + quote
		backslashes := 0
		for i := end - 1; i >= start && s.data[i] == '\\'; i-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			s.pos = end + 1
			return s.data[start:end], nil
		}
		search = end + 1
	}
}

func (s *jsonScanner) readString() (string, error) {
	if s.consumeNull() {
		return "", nil
	}
	raw, err := s.readRawString()
	if err != nil {
		return "", err
	}
	return decodeJSONString(raw)
}

func (s *jsonScanner) readTimestamp() (time.Time, error) {
	if s.consumeNull() {
		return time.Time{}, nil
	}
	raw, err := s.readRawString()
	if err != nil {
		return time.Time{}, err
	}
	decoded, err := decodeJSONString(raw)
	if err != nil {
		return time.Time{}, err
	}
	return parseOptionalUTCTime(decoded), nil
}

func decodeJSONString(raw []byte) (string, error) {
	if !bytes.ContainsRune(raw, '\\') && utf8.Valid(raw) {
		return string(raw), nil
	}
	quoted := make([]byte, 0, len(raw)+2)
	quoted = append(quoted, '"')
	quoted = append(quoted, raw...)
	quoted = append(quoted, '"')
	var decoded string
	if err := json.Unmarshal(quoted, &decoded); err != nil {
		return "", err
	}
	return decoded, nil
}

func (s *jsonScanner) readBool() (bool, error) {
	if s.consumeNull() {
		return false, nil
	}
	if len(s.data)-s.pos >= 4 && s.data[s.pos] == 't' && s.data[s.pos+1] == 'r' && s.data[s.pos+2] == 'u' && s.data[s.pos+3] == 'e' {
		s.pos += 4
		return true, nil
	}
	if len(s.data)-s.pos >= 5 && s.data[s.pos] == 'f' && s.data[s.pos+1] == 'a' && s.data[s.pos+2] == 'l' && s.data[s.pos+3] == 's' && s.data[s.pos+4] == 'e' {
		s.pos += 5
		return false, nil
	}
	return false, fmt.Errorf("expected bool at offset %d", s.pos)
}

func (s *jsonScanner) readNumberRaw() ([]byte, error) {
	start := s.pos
	for s.pos < len(s.data) {
		c := s.data[s.pos]
		if (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E' {
			s.pos++
			continue
		}
		break
	}
	if start == s.pos {
		return nil, fmt.Errorf("expected number at offset %d", s.pos)
	}
	return s.data[start:s.pos], nil
}

func (s *jsonScanner) readInt() (int, error) {
	if s.consumeNull() {
		return 0, nil
	}
	raw, err := s.readNumberRaw()
	if err != nil {
		return 0, err
	}
	v, ok := parseIntASCII(raw)
	if !ok {
		return 0, fmt.Errorf("invalid integer value %q", raw)
	}
	return int(v), nil
}

func (s *jsonScanner) readFloat() (float64, error) {
	if s.consumeNull() {
		return 0, nil
	}
	raw, err := s.readNumberRaw()
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(string(raw), 64)
}

func (s *jsonScanner) readFlexInt64() (int64, error) {
	if s.consumeNull() {
		return 0, nil
	}
	if s.pos < len(s.data) && s.data[s.pos] == '"' {
		v, err := s.readString()
		if err != nil {
			return 0, err
		}
		return parseFlexInt64Text(bytes.TrimSpace([]byte(v)))
	}
	raw, err := s.readNumberRaw()
	if err != nil {
		return 0, err
	}
	return parseFlexInt64Text(raw)
}

func parseFlexInt64Text(raw []byte) (int64, error) {
	if len(raw) == 0 {
		return 0, nil
	}
	if v, ok := parseInt64ASCII(raw); ok {
		return v, nil
	}
	if !bytes.ContainsAny(raw, ".eE") {
		_, err := strconv.ParseInt(string(raw), 10, 64)
		return 0, fmt.Errorf("invalid integer value %q: %w", raw, err)
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid integer value %q: %w", raw, err)
	}
	return int64(f), nil
}

func parseIntASCII(raw []byte) (int64, bool) {
	return parseInt64ASCII(raw)
}

func (s *jsonScanner) readRawValue() ([]byte, error) {
	s.skipWhitespace()
	start := s.pos
	if err := s.skipValue(); err != nil {
		return nil, err
	}
	return s.data[start:s.pos], nil
}

type nodeBatchJob struct {
	start  int
	values []jsontext.Value
}

type nodeBatchResult struct {
	nodes []Node
	err   error
}

func (s *jsonScanner) readNodeArray() ([]Node, error) {
	if err := s.expect('['); err != nil {
		return nil, err
	}
	workers := min(4, runtime.GOMAXPROCS(0))
	if workers < 1 {
		workers = 1
	}
	jobs := make(chan nodeBatchJob, workers)
	results := make(map[int]nodeBatchResult)
	var resultsMu sync.Mutex
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			intern := newStringInterner()
			for job := range jobs {
				decoded := make([]Node, len(job.values))
				var decodeErr error
				for i, value := range job.values {
					decoded[i], decodeErr = decodeNodeValue(value, true, intern)
					if decodeErr != nil {
						break
					}
				}
				resultsMu.Lock()
				results[job.start] = nodeBatchResult{nodes: decoded, err: decodeErr}
				resultsMu.Unlock()
			}
		})
	}

	const batchSize = 8
	batch := make([]jsontext.Value, 0, batchSize)
	total := 0
	var scanErr error
	s.skipWhitespace()
	if !s.consume(']') {
		for {
			raw, err := s.readRawValue()
			if err != nil {
				scanErr = err
				break
			}
			batch = append(batch, jsontext.Value(raw))
			total++
			if len(batch) == batchSize {
				jobs <- nodeBatchJob{start: total - len(batch), values: batch}
				batch = make([]jsontext.Value, 0, batchSize)
			}
			s.skipWhitespace()
			if s.consume(']') {
				break
			}
			if err := s.expect(','); err != nil {
				scanErr = err
				break
			}
			s.skipWhitespace()
		}
	}
	if len(batch) > 0 {
		jobs <- nodeBatchJob{start: total - len(batch), values: batch}
	}
	close(jobs)
	wg.Wait()
	if scanErr != nil {
		return nil, scanErr
	}

	nodes := make([]Node, 0, total)
	for start := 0; start < total; {
		resultsMu.Lock()
		result, ok := results[start]
		resultsMu.Unlock()
		if !ok {
			return nil, errors.New("missing decoded node batch")
		}
		if result.err != nil {
			return nil, result.err
		}
		nodes = append(nodes, result.nodes...)
		start += len(result.nodes)
	}
	return nodes, nil
}

func readNodeArrayHybrid(d *jsontext.Decoder, data []byte) ([]Node, bool, error) {
	tok, err := d.ReadToken()
	if err != nil {
		return nil, false, err
	}
	if tok.Kind() != jsontext.KindBeginArray {
		return nil, false, fmt.Errorf("nodes data: expected array, got %s", tok.Kind())
	}
	start := int(d.InputOffset()) - 1
	if start < 0 || start >= len(data) || data[start] != '[' {
		return nil, false, errors.New("nodes data array offset outside response")
	}
	s := &jsonScanner{data: data, pos: start}
	nodes, err := s.readNodeArray()
	if err != nil {
		return nil, false, err
	}
	s.skipWhitespace()
	if s.pos >= len(data) || data[s.pos] != '}' {
		return nil, false, nil
	}
	s.pos++
	if s.remaining() != 0 {
		return nil, false, errors.New("unexpected trailing JSON data")
	}
	return nodes, true, nil
}

func readNodeArrayTokens(d *jsontext.Decoder, data []byte) ([]Node, error) {
	tok, err := d.ReadToken()
	if err != nil {
		return nil, err
	}
	if tok.Kind() != jsontext.KindBeginArray {
		return nil, fmt.Errorf("nodes data: expected array, got %s", tok.Kind())
	}
	workers := min(4, runtime.GOMAXPROCS(0))
	if workers < 1 {
		workers = 1
	}
	jobs := make(chan nodeBatchJob, workers)
	results := make(map[int]nodeBatchResult)
	var resultsMu sync.Mutex
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			intern := newStringInterner()
			for job := range jobs {
				decoded := make([]Node, len(job.values))
				var decodeErr error
				for i, value := range job.values {
					decoded[i], decodeErr = decodeNodeValue(value, true, intern)
					if decodeErr != nil {
						break
					}
				}
				resultsMu.Lock()
				results[job.start] = nodeBatchResult{nodes: decoded, err: decodeErr}
				resultsMu.Unlock()
			}
		})
	}

	const batchSize = 8
	batch := make([]jsontext.Value, 0, batchSize)
	total := 0
	var scanErr error
	for d.PeekKind() != jsontext.KindEndArray {
		value, err := d.ReadValue()
		if err != nil {
			scanErr = err
			break
		}
		end := d.InputOffset()
		start := end - int64(len(value))
		if start < 0 || end > int64(len(data)) {
			scanErr = errors.New("node value offset outside response")
			break
		}
		batch = append(batch, jsontext.Value(data[start:end]))
		total++
		if len(batch) == batchSize {
			jobs <- nodeBatchJob{start: total - len(batch), values: batch}
			batch = make([]jsontext.Value, 0, batchSize)
		}
	}
	if scanErr == nil {
		if _, err := d.ReadToken(); err != nil {
			scanErr = err
		}
	}
	if len(batch) > 0 {
		jobs <- nodeBatchJob{start: total - len(batch), values: batch}
	}
	close(jobs)
	wg.Wait()
	if scanErr != nil {
		return nil, scanErr
	}

	nodes := make([]Node, 0, total)
	for start := 0; start < total; {
		resultsMu.Lock()
		result, ok := results[start]
		resultsMu.Unlock()
		if !ok {
			return nil, errors.New("missing decoded node batch")
		}
		if result.err != nil {
			return nil, result.err
		}
		nodes = append(nodes, result.nodes...)
		start += len(result.nodes)
	}
	return nodes, nil
}

type stringInterner struct {
	values [16][2]string
	used   [16][2]bool
	next   [16]int
}

func newStringInterner() *stringInterner {
	return &stringInterner{}
}

func (in *stringInterner) intern(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	if in == nil || len(raw) > 64 || bytes.ContainsRune(raw, '\\') {
		return decodeJSONString(raw)
	}
	slot := (len(raw)*31 + int(raw[0])) & 15
	for way := 0; way < 2; way++ {
		if in.used[slot][way] && in.values[slot][way] == string(raw) {
			return in.values[slot][way], nil
		}
	}
	decoded := string(raw)
	if !utf8.Valid(raw) {
		var err error
		decoded, err = decodeJSONString(raw)
		if err != nil {
			return "", err
		}
	}
	way := in.next[slot]
	in.values[slot][way] = decoded
	in.used[slot][way] = true
	in.next[slot] = (way + 1) % 2
	return decoded, nil
}

func (s *jsonScanner) readInternedString() (string, error) {
	if s.consumeNull() {
		return "", nil
	}
	raw, err := s.readRawString()
	if err != nil {
		return "", err
	}
	return s.intern.intern(raw)
}

func (s *jsonScanner) skipValue() error {
	s.skipWhitespace()
	if s.pos >= len(s.data) {
		return io.ErrUnexpectedEOF
	}
	start := s.pos
	switch s.data[s.pos] {
	case '"':
		_, err := s.readRawString()
		return err
	case '{', '[':
		depth := 0
		for s.pos < len(s.data) {
			quoteRel := bytes.IndexByte(s.data[s.pos:], '"')
			scanEnd := len(s.data)
			if quoteRel >= 0 {
				scanEnd = s.pos + quoteRel
			}
			for s.pos < scanEnd {
				c := s.data[s.pos]
				s.pos++
				switch c {
				case '{', '[':
					depth++
				case '}', ']':
					depth--
					if depth == 0 {
						return nil
					}
				}
			}
			if quoteRel < 0 {
				return io.ErrUnexpectedEOF
			}
			s.pos++
			stringStart := s.pos
			for {
				endRel := bytes.IndexByte(s.data[stringStart:], '"')
				if endRel < 0 {
					return io.ErrUnexpectedEOF
				}
				end := stringStart + endRel
				backslashes := 0
				for i := end - 1; i >= stringStart && s.data[i] == '\\'; i-- {
					backslashes++
				}
				if backslashes%2 == 0 {
					s.pos = end + 1
					break
				}
				stringStart = end + 1
			}
		}
		return io.ErrUnexpectedEOF
	default:
		for s.pos < len(s.data) {
			switch s.data[s.pos] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				if s.pos == start {
					return fmt.Errorf("expected value at offset %d", start)
				}
				return nil
			}
			s.pos++
		}
		if s.pos == start {
			return fmt.Errorf("expected value at offset %d", start)
		}
		return nil
	}
}

func readOptionalInt(d *jsontext.Decoder) (value int, isNull bool, err error) {
	tok, err := d.ReadToken()
	if err != nil {
		return 0, false, err
	}
	if tok.Kind() == jsontext.KindNull {
		return 0, true, nil
	}
	if tok.Kind() != jsontext.KindNumber {
		return 0, false, fmt.Errorf("expected number, got %s", tok.Kind())
	}
	v, err := tok.Int()
	if err != nil {
		return 0, false, err
	}
	return int(v), false, nil
}

func finishJSONDecode(d *jsontext.Decoder) error {
	_, err := d.ReadToken()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("unexpected trailing JSON value")
}

func scanNode(s *jsonScanner, node *Node) error {
	if s.consumeNull() {
		return nil
	}
	if err := s.beginObject(); err != nil {
		return err
	}
	var id, infoID string
	for {
		key, ok, err := s.nextObjectKey()
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		switch strings.ToLower(string(key)) {
		case "id":
			id, err = s.readString()
		case "name":
			node.Name, err = s.readString()
		case "kind":
			var v string
			v, err = s.readInternedString()
			node.Kind = NodeKind(v)
		case "status":
			var v string
			v, err = s.readInternedString()
			node.Status = NodeStatus(v)
		case "ownerid":
			node.OwnerID, err = s.readInternedString()
		case "isroot":
			node.IsRoot, err = s.readBool()
		case "parents":
			node.Parents, err = s.readStringArray()
		case "parentmap":
			node.ParentMap, err = s.readStringArrayMap()
		case "createddate":
			node.CreatedDate, err = s.readTimestamp()
		case "modifieddate":
			node.ModifiedDate, err = s.readTimestamp()
		case "contentproperties":
			node.ContentProperties, err = scanContentProperties(s)
		case "settings":
			node.Settings, err = scanNodeSettings(s)
		case "info":
			infoID, err = scanInfoNodeID(s)
		default:
			err = s.skipValue()
		}
		if err != nil {
			return err
		}
	}
	node.ID = id
	if node.ID == "" {
		node.ID = infoID
	}
	return nil
}

func scanContentProperties(s *jsonScanner) (*ContentProperties, error) {
	if s.consumeNull() {
		return nil, nil
	}
	if err := s.beginObject(); err != nil {
		return nil, err
	}
	cp := &ContentProperties{}
	for {
		key, ok, err := s.nextObjectKey()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		switch strings.ToLower(string(key)) {
		case "version":
			cp.Version, err = s.readInt()
		case "size":
			cp.Size, err = s.readFlexInt64()
		case "md5":
			cp.MD5, err = s.readInternedString()
		case "contenttype":
			cp.ContentType, err = s.readInternedString()
		case "extension":
			cp.Extension, err = s.readInternedString()
		case "contentdate":
			cp.ContentDate, err = s.readTimestamp()
		case "image":
			cp.Image, err = scanImageProperties(s)
		case "video":
			cp.Video, err = scanVideoProperties(s)
		default:
			err = s.skipValue()
		}
		if err != nil {
			return nil, err
		}
	}
	return cp, nil
}

func scanImageProperties(s *jsonScanner) (*ImageProperties, error) {
	if s.consumeNull() {
		return nil, nil
	}
	if err := s.beginObject(); err != nil {
		return nil, err
	}
	ip := &ImageProperties{}
	for {
		key, ok, err := s.nextObjectKey()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		switch strings.ToLower(string(key)) {
		case "width":
			ip.Width, err = s.readInt()
		case "height":
			ip.Height, err = s.readInt()
		case "make":
			ip.Make, err = s.readInternedString()
		case "model":
			ip.Model, err = s.readInternedString()
		case "iso":
			ip.ISO, err = s.readInt()
		case "aperturevalue":
			ip.ApertureValue, err = s.readInternedString()
		case "focallength":
			ip.FocalLength, err = s.readInternedString()
		case "exposuretime":
			ip.ExposureTime, err = s.readInternedString()
		case "datetime":
			ip.DateTime, err = s.readTimestamp()
		case "datetimeoriginal":
			ip.DateTimeOriginal, err = s.readTimestamp()
		case "datetimedigitized":
			ip.DateTimeDigitized, err = s.readTimestamp()
		case "location":
			ip.Location, err = s.readInternedString()
		default:
			err = s.skipValue()
		}
		if err != nil {
			return nil, err
		}
	}
	return ip, nil
}

func scanVideoProperties(s *jsonScanner) (*VideoProperties, error) {
	if s.consumeNull() {
		return nil, nil
	}
	if err := s.beginObject(); err != nil {
		return nil, err
	}
	vp := &VideoProperties{}
	for {
		key, ok, err := s.nextObjectKey()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		switch strings.ToLower(string(key)) {
		case "width":
			vp.Width, err = s.readInt()
		case "height":
			vp.Height, err = s.readInt()
		case "duration":
			vp.Duration, err = s.readFloat()
		case "videocodec":
			vp.VideoCodec, err = s.readInternedString()
		case "audiocodec":
			vp.AudioCodec, err = s.readInternedString()
		case "framerate":
			vp.FrameRate, err = s.readFloat()
		case "bitrate":
			vp.Bitrate, err = s.readFlexInt64()
		default:
			err = s.skipValue()
		}
		if err != nil {
			return nil, err
		}
	}
	return vp, nil
}

func scanNodeSettings(s *jsonScanner) (*NodeSettings, error) {
	if s.consumeNull() {
		return nil, nil
	}
	if err := s.beginObject(); err != nil {
		return nil, err
	}
	settings := &NodeSettings{}
	for {
		key, ok, err := s.nextObjectKey()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		switch strings.ToLower(string(key)) {
		case "favorite":
			settings.Favorite, err = s.readBool()
		case "hidden":
			settings.Hidden, err = s.readBool()
		default:
			err = s.skipValue()
		}
		if err != nil {
			return nil, err
		}
	}
	return settings, nil
}

func scanInfoNodeID(s *jsonScanner) (string, error) {
	if s.consumeNull() {
		return "", nil
	}
	if err := s.beginObject(); err != nil {
		return "", err
	}
	var id string
	for {
		key, ok, err := s.nextObjectKey()
		if err != nil {
			return "", err
		}
		if !ok {
			break
		}
		if strings.EqualFold(string(key), "nodeId") {
			id, err = s.readString()
		} else {
			err = s.skipValue()
		}
		if err != nil {
			return "", err
		}
	}
	return id, nil
}

func (s *jsonScanner) readStringArray() ([]string, error) {
	if s.consumeNull() {
		return nil, nil
	}
	if err := s.expect('['); err != nil {
		return nil, err
	}
	values := make([]string, 0)
	s.skipWhitespace()
	if s.consume(']') {
		return values, nil
	}
	for {
		v, err := s.readInternedString()
		if err != nil {
			return nil, err
		}
		values = append(values, v)
		s.skipWhitespace()
		if s.consume(']') {
			return values, nil
		}
		if err := s.expect(','); err != nil {
			return nil, err
		}
		s.skipWhitespace()
	}
}

func (s *jsonScanner) readStringArrayMap() (map[string][]string, error) {
	if s.consumeNull() {
		return nil, nil
	}
	if err := s.beginObject(); err != nil {
		return nil, err
	}
	values := make(map[string][]string)
	for {
		key, ok, err := s.nextObjectKey()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		keyString, err := s.intern.intern(key)
		if err != nil {
			return nil, err
		}
		values[keyString], err = s.readStringArray()
		if err != nil {
			return nil, err
		}
	}
	return values, nil
}
