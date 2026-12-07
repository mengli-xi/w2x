package getdata

// 本文件是 CP5-SINGLEPASS 之前的逐层解析器原样副本，只作为新旧对拍的对照实现：
// 它不参与产品代码，也不能被非测试代码引用。
//
// 复制时的改名规则是机械的：包级函数与自由函数加 legacy 前缀，解析用的 object/objectMember
// 换成 legacyObject/legacyObjectMember。输出类型（Response/Record/Field 等）、请求类型
// （Request/RequestKind）、recordMode 枚举、MaxDiscoverCount 与 identifierValid 属于输入输出
// 契约，不是解析实现，因此直接复用真实定义；sameStrings 这类纯比较辅助函数一并复制，保持对照
// 实现自足。
//
// 删除本文件会同时删掉对拍证据：新增或修改 parseResponse 时必须继续让它与 legacyParseResponse
// 完全一致（见 parse_parity_test.go）。

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"sort"
	"strconv"
)

// legacyParseResponse 是旧实现：逐层按 token 解析，每层对上一层留下的 RawMessage 新开 decoder。
func legacyParseResponse(body []byte, request Request) (*Response, error) {
	top, ok := legacyParseJSONObject(body)
	if !ok {
		return nil, responseInvalid("$")
	}
	ecRaw, ok := top.lookup("ec")
	if !ok {
		return nil, responseInvalid("$.ec")
	}
	ec, ok := legacyIntegerValue(ecRaw)
	if !ok || ec != 0 {
		return nil, responseInvalid("$.ec")
	}
	dataRaw, ok := top.lookup("data")
	if !ok {
		return nil, responseInvalid("$.data")
	}
	inner, ok := legacyParseJSONObject(dataRaw)
	if !ok {
		return nil, responseInvalid("$.data")
	}
	newIDs, err := legacyParseIDArray(inner, "newIds", "$.data.newIds")
	if err != nil {
		return nil, err
	}
	switch request.kind {
	case KindDiscover:
		if len(newIDs) > request.count {
			return nil, responseInvalid("$.data.newIds")
		}
	default:
		if len(newIDs) != 0 {
			return nil, responseInvalid("$.data.newIds")
		}
	}
	refreshIDs, err := legacyParseIDArray(inner, "ids", "$.data.ids")
	if err != nil {
		return nil, err
	}
	if !legacySameStrings(refreshIDs, request.ids) {
		return nil, responseInvalid("$.data.ids")
	}
	recordsRaw, ok := inner.lookup("data")
	if !ok {
		return nil, responseInvalid("$.data.data")
	}
	recordsObject, ok := legacyParseJSONObject(recordsRaw)
	if !ok {
		return nil, responseInvalid("$.data.data")
	}

	mode := recordFull
	if request.kind == KindRefresh && request.statuses != nil {
		mode = recordStatusRefresh
	}
	allowed := make(map[string]struct{}, len(newIDs)+len(refreshIDs))
	for _, id := range newIDs {
		allowed[id] = struct{}{}
	}
	for _, id := range refreshIDs {
		allowed[id] = struct{}{}
	}
	records := make(map[string]Record, len(recordsObject))
	keys := make([]string, 0, len(recordsObject))
	seenKeys := make(map[string]struct{}, len(recordsObject))
	for _, member := range recordsObject {
		if _, duplicate := seenKeys[member.Name]; duplicate {
			return nil, responseInvalid("$.data.data")
		}
		seenKeys[member.Name] = struct{}{}
		keys = append(keys, member.Name)
	}
	sort.Strings(keys)
	byKey := make(map[string]json.RawMessage, len(recordsObject))
	for _, member := range recordsObject {
		byKey[member.Name] = member.Value
	}
	for _, key := range keys {
		if _, ok := allowed[key]; !ok {
			return nil, responseInvalid("$.data.data")
		}
		record, recordErr := legacyParseRecord(key, byKey[key], mode)
		if recordErr != nil {
			return nil, recordErr
		}
		records[key] = record
	}
	for _, id := range newIDs {
		if _, ok := records[id]; !ok {
			return nil, responseInvalid("$.data.data")
		}
	}
	missing := make([]string, 0, len(refreshIDs))
	for _, id := range refreshIDs {
		if _, ok := records[id]; !ok {
			missing = append(missing, id)
		}
	}

	lastID, err := legacyOptionalIdentifier(inner, "lastId", "$.data.lastId")
	if err != nil {
		return nil, err
	}
	endID, err := legacyOptionalIdentifier(inner, "endId", "$.data.endId")
	if err != nil {
		return nil, err
	}
	hasNew, err := legacyOptionalBool(inner, "hasNew", "$.data.hasNew")
	if err != nil {
		return nil, err
	}

	switch request.kind {
	case KindDiscover:
		if len(newIDs) > 0 {
			if lastID == nil || *lastID != newIDs[len(newIDs)-1] {
				return nil, responseInvalid("$.data.lastId")
			}
		} else if lastID != nil {
			return nil, responseInvalid("$.data.lastId")
		}
	case KindRefresh, KindComposerTime:
		if lastID != nil {
			return nil, responseInvalid("$.data.lastId")
		}
	case KindEndProbe:
		if (lastID == nil) != (endID == nil) {
			return nil, responseInvalid("$.data.lastId")
		}
		if lastID != nil && *lastID != *endID {
			return nil, responseInvalid("$.data.lastId")
		}
	}

	composerTime, err := legacyParseComposerTime(inner, request)
	if err != nil {
		return nil, err
	}
	if request.kind != KindDiscover && hasNew != nil {
		return nil, responseInvalid("$.data.hasNew")
	}

	var anchor *AnchorCheck
	if request.Anchor() != "" {
		anchor = &AnchorCheck{ID: request.Anchor(), Present: composerTime != nil, Time: composerTime}
	}

	pageSize := 0
	if request.kind == KindDiscover {
		pageSize = request.count
	}
	return &Response{
		Kind:              request.kind,
		NewIDs:            newIDs,
		RefreshIDs:        refreshIDs,
		Records:           records,
		MissingRefreshIDs: missing,
		LastID:            lastID,
		EndID:             endID,
		HasNew:            hasNew,
		ComposerTime:      composerTime,
		Anchor:            anchor,
		StatusRefresh:     mode == recordStatusRefresh,
		Server:            legacyParseServerIdentity(top),
		PageSize:          pageSize,
		BodyBytes:         len(body),
	}, nil
}

// legacyParseRecord 是 parseRecord 的旧实现。
func legacyParseRecord(id string, raw json.RawMessage, mode recordMode) (Record, error) {
	path := "$.data.data[id]"
	object, ok := legacyParseJSONObject(raw)
	if !ok {
		return Record{}, responseInvalid(path)
	}
	recordID, ok := legacyMustString(object, "id")
	if !ok || recordID == "" || recordID != id {
		return Record{}, responseInvalid(path + ".id")
	}
	req, err := legacyParseRequestSide(object, path+".req", mode)
	if err != nil {
		return Record{}, err
	}
	res, err := legacyParseResponseSide(object, path+".res", mode)
	if err != nil {
		return Record{}, err
	}
	return Record{
		ID:           recordID,
		URL:          object.field("url"),
		StartTime:    object.field("startTime"),
		EndTime:      object.field("endTime"),
		IsHTTPS:      object.boolFlag("isHttps"),
		DNSTime:      object.field("dnsTime"),
		HTTPSTime:    object.field("httpsTime"),
		RequestTime:  object.field("requestTime"),
		ResponseTime: object.field("responseTime"),
		TTFB:         object.field("ttfb"),
		ErrMsg:       object.field("errMsg"),
		ReqError:     object.boolFlag("reqError"),
		ResError:     object.boolFlag("resError"),
		CaptureError: object.boolFlag("captureError"),
		FromComposer: object.truthyFlag("fc"),
		Req:          req,
		Res:          res,
		Rules:        legacyParseRules(object),
	}, nil
}

// legacyParseRequestSide 是 parseRequestSide 的旧实现。
func legacyParseRequestSide(object legacyObject, path string, mode recordMode) (*RequestSide, error) {
	raw, ok := object.lookup("req")
	if !ok {
		return nil, nil
	}
	fields, ok := legacyParseJSONObject(raw)
	if !ok {
		return nil, nil
	}
	body, err := legacyParseBody(fields, path, mode)
	if err != nil {
		return nil, err
	}
	return &RequestSide{
		Method:      fields.field("method"),
		IP:          fields.field("ip"),
		HTTPVersion: fields.field("httpVersion"),
		Headers:     legacyParseHeaderBlock(fields, "headers", "rawHeaderNames"),
		Trailers:    legacyParseHeaderBlock(fields, "trailers", "rawTrailerNames"),
		Body:        body,
	}, nil
}

// legacyParseResponseSide 是 parseResponseSide 的旧实现。
func legacyParseResponseSide(object legacyObject, path string, mode recordMode) (*ResponseSide, error) {
	raw, ok := object.lookup("res")
	if !ok {
		return nil, nil
	}
	fields, ok := legacyParseJSONObject(raw)
	if !ok {
		return nil, nil
	}
	body, err := legacyParseBody(fields, path, mode)
	if err != nil {
		return nil, err
	}
	return &ResponseSide{
		StatusCode: fields.field("statusCode"),
		Headers:    legacyParseHeaderBlock(fields, "headers", "rawHeaderNames"),
		Trailers:   legacyParseHeaderBlock(fields, "trailers", "rawTrailerNames"),
		Body:       body,
	}, nil
}

// legacyParseBody 是 parseBody 的旧实现。
func legacyParseBody(fields legacyObject, path string, mode recordMode) (Body, error) {
	body := Body{
		Text:      fields.field("body"),
		Base64:    fields.field("base64"),
		PreLen:    fields.field("preLen"),
		Size:      fields.field("size"),
		UnzipSize: fields.field("unzipSize"),
	}
	if body.PreLen.Present() && mode == recordFull {
		return Body{}, responseInvalid(path + ".preLen")
	}
	return body, nil
}

// legacyParseHeaderBlock 是 parseHeaderBlock 的旧实现。
func legacyParseHeaderBlock(container legacyObject, key, rawNamesKey string) HeaderBlock {
	raw, ok := container.lookup(key)
	if !ok {
		return HeaderBlock{}
	}
	members, ok := legacyParseJSONObject(raw)
	if !ok {
		return HeaderBlock{}
	}
	block := HeaderBlock{Present: true, Fields: make([]HeaderField, 0, len(members))}
	for _, member := range members {
		values, ok := legacyParseHeaderValues(member.Value)
		if !ok {
			block.Fields = append(block.Fields, HeaderField{Name: member.Name, Invalid: true})
			continue
		}
		block.Fields = append(block.Fields, HeaderField{Name: member.Name, Values: values})
	}
	if rawNamesRaw, ok := container.lookup(rawNamesKey); ok {
		block.RawNames = legacyParseRawNames(rawNamesRaw)
	}
	return block
}

// legacyParseHeaderValues 是 parseHeaderValues 的旧实现。
func legacyParseHeaderValues(raw json.RawMessage) ([]string, bool) {
	value := legacyDecodeField(raw)
	if text, ok := value.Text(); ok {
		return []string{text}, true
	}
	if value.Kind() != FieldOther {
		return nil, false
	}
	entries, ok := legacyParseJSONArray(raw)
	if !ok {
		return nil, false
	}
	values := make([]string, 0, len(entries))
	for _, entry := range entries {
		text, ok := legacyDecodeField(entry).Text()
		if !ok {
			return nil, false
		}
		values = append(values, text)
	}
	return values, true
}

// legacyParseRawNames 是 parseRawNames 的旧实现。
func legacyParseRawNames(raw json.RawMessage) map[string]string {
	members, ok := legacyParseJSONObject(raw)
	if !ok {
		return nil
	}
	names := make(map[string]string, len(members))
	for _, member := range members {
		text, ok := legacyDecodeField(member.Value).Text()
		if !ok || text == "" {
			continue
		}
		names[member.Name] = text
	}
	if len(names) == 0 {
		return nil
	}
	return names
}

// legacyParseRules 是 parseRules 的旧实现。
func legacyParseRules(record legacyObject) Rules {
	raw, ok := record.lookup("rules")
	if !ok {
		return Rules{}
	}
	members, ok := legacyParseJSONObject(raw)
	if !ok {
		return Rules{}
	}
	rules := Rules{Present: true, Groups: make([]RuleGroup, 0, len(members))}
	for _, member := range members {
		rules.Groups = append(rules.Groups, legacyParseRuleGroup(member))
	}
	return rules
}

// legacyParseRuleGroup 是 parseRuleGroup 的旧实现。
func legacyParseRuleGroup(member legacyObjectMember) RuleGroup {
	group := RuleGroup{Operator: member.Name}
	fields, ok := legacyParseJSONObject(member.Value)
	if !ok {
		group.Top = RuleEntry{Invalid: true}
		return group
	}
	group.Top = legacyParseRuleEntry(fields)
	listRaw, ok := fields.lookup("list")
	if !ok {
		return group
	}
	entries, ok := legacyParseJSONArray(listRaw)
	if !ok || len(entries) == 0 {
		return group
	}
	group.List = make([]RuleEntry, 0, len(entries))
	for _, entry := range entries {
		listFields, ok := legacyParseJSONObject(entry)
		if !ok {
			group.List = append(group.List, RuleEntry{Invalid: true})
			continue
		}
		group.List = append(group.List, legacyParseRuleEntry(listFields))
	}
	return group
}

// legacyParseRuleEntry 是 parseRuleEntry 的旧实现。
func legacyParseRuleEntry(fields legacyObject) RuleEntry {
	return RuleEntry{
		File:       fields.field("file"),
		RawPattern: fields.field("rawPattern"),
		Raw:        fields.field("raw"),
	}
}

// legacyParseComposerTime 是 parseComposerTime 的旧实现。
func legacyParseComposerTime(inner legacyObject, request Request) (*ComposerTime, error) {
	raw, ok := inner.lookup("composerTime")
	if !ok {
		return nil, nil
	}
	if request.kind != KindComposerTime && request.Anchor() == "" {
		return nil, responseInvalid("$.data.composerTime")
	}
	fields, ok := legacyParseJSONObject(raw)
	if !ok {
		return nil, responseInvalid("$.data.composerTime")
	}
	for _, member := range fields {
		switch member.Name {
		case "startTime", "dnsTime", "requestTime", "responseTime", "endTime":
		default:
			return nil, responseInvalid("$.data.composerTime")
		}
	}
	startTime, ok := legacyIntegerValue(fields.mustRaw("startTime"))
	if !ok || startTime <= 0 {
		return nil, responseInvalid("$.data.composerTime.startTime")
	}
	composer := ComposerTime{StartTime: startTime}
	for _, field := range []struct {
		key    string
		target **int64
	}{
		{key: "dnsTime", target: &composer.DNSTime},
		{key: "requestTime", target: &composer.RequestTime},
		{key: "responseTime", target: &composer.ResponseTime},
		{key: "endTime", target: &composer.EndTime},
	} {
		value, valueErr := legacyOptionalInt64(fields, field.key, "$.data.composerTime."+field.key)
		if valueErr != nil {
			return nil, valueErr
		}
		*field.target = value
	}
	return &composer, nil
}

// legacyParseServerIdentity 是 parseServerIdentity 的旧实现。
func legacyParseServerIdentity(top legacyObject) *ServerIdentity {
	raw, ok := top.lookup("server")
	if !ok {
		return nil
	}
	fields, ok := legacyParseJSONObject(raw)
	if !ok {
		return nil
	}
	identity := &ServerIdentity{
		PID:  legacyPositiveInt(fields, "pid"),
		Port: legacyPositiveInt(fields, "port"),
	}
	if version, ok := top.field("version").Text(); ok && version != "" {
		identity.Version = version
	} else if version, ok := fields.field("version").Text(); ok {
		identity.Version = version
	}
	return identity
}

// legacyPositiveInt 是 positiveInt 的旧实现。
func legacyPositiveInt(fields legacyObject, key string) int {
	raw, ok := fields.lookup(key)
	if !ok {
		return 0
	}
	value, ok := legacyIntegerValue(raw)
	if !ok || value <= 0 || value > math.MaxInt32 {
		return 0
	}
	return int(value)
}

// legacyParseIDArray 是 parseIDArray 的旧实现。
func legacyParseIDArray(fields legacyObject, key, path string) ([]string, error) {
	raw, ok := fields.lookup(key)
	if !ok {
		return nil, responseInvalid(path)
	}
	entries, ok := legacyParseStringArray(raw)
	if !ok {
		return nil, responseInvalid(path)
	}
	if len(entries) > MaxDiscoverCount {
		return nil, responseInvalid(path)
	}
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if !identifierValid(entry) {
			return nil, responseInvalid(path)
		}
		if _, duplicate := seen[entry]; duplicate {
			return nil, responseInvalid(path)
		}
		seen[entry] = struct{}{}
	}
	return entries, nil
}

// legacyOptionalIdentifier 是 optionalIdentifier 的旧实现。
func legacyOptionalIdentifier(fields legacyObject, key, path string) (*string, error) {
	value, err := legacyOptionalString(fields, key, path)
	if err != nil {
		return nil, err
	}
	if value == nil {
		return nil, nil
	}
	if !identifierValid(*value) {
		return nil, responseInvalid(path)
	}
	return value, nil
}

// legacyObject 是旧实现里保留成员顺序的 JSON 对象，成员值是原始字节。
type legacyObject []legacyObjectMember

// legacyObjectMember 是旧实现的对象成员及其 RawMessage 值。
type legacyObjectMember struct {
	Name  string
	Value json.RawMessage
}

// lookup 是 object.lookup 的旧实现：重复键以最后一次出现为准。
func (o legacyObject) lookup(name string) (json.RawMessage, bool) {
	var value json.RawMessage
	found := false
	for _, member := range o {
		if member.Name == name {
			value = member.Value
			found = true
		}
	}
	return value, found
}

// mustRaw 是 object.mustRaw 的旧实现。
func (o legacyObject) mustRaw(name string) json.RawMessage {
	value, _ := o.lookup(name)
	return value
}

// field 是 object.field 的旧实现。
func (o legacyObject) field(name string) Field {
	raw, ok := o.lookup(name)
	if !ok {
		return Field{}
	}
	return legacyDecodeField(raw)
}

// boolFlag 是 object.boolFlag 的旧实现。
func (o legacyObject) boolFlag(name string) bool {
	value, ok := o.field(name).Boolean()
	return ok && value
}

// truthyFlag 是 object.truthyFlag 的旧实现。
func (o legacyObject) truthyFlag(name string) bool {
	value := o.field(name)
	if flag, ok := value.Boolean(); ok {
		return flag
	}
	if number, ok := value.Number(); ok {
		return number == 1
	}
	return false
}

// legacyParseJSONObject 是 parseJSONObject 的旧实现。
func legacyParseJSONObject(raw []byte) (legacyObject, bool) {
	members := make(legacyObject, 0, 8)
	ok := legacyDecodeDocument(raw, func(decoder *json.Decoder) bool {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		delim, isDelim := token.(json.Delim)
		if !isDelim || delim != '{' {
			return false
		}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return false
			}
			name, isString := keyToken.(string)
			if !isString {
				return false
			}
			var value json.RawMessage
			if err := decoder.Decode(&value); err != nil {
				return false
			}
			members = append(members, legacyObjectMember{Name: name, Value: value})
		}
		_, err = decoder.Token()
		return err == nil
	})
	if !ok {
		return nil, false
	}
	return members, true
}

// legacyParseJSONArray 是 parseJSONArray 的旧实现。
func legacyParseJSONArray(raw []byte) ([]json.RawMessage, bool) {
	entries := make([]json.RawMessage, 0, 4)
	ok := legacyDecodeDocument(raw, func(decoder *json.Decoder) bool {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		delim, isDelim := token.(json.Delim)
		if !isDelim || delim != '[' {
			return false
		}
		for decoder.More() {
			var entry json.RawMessage
			if err := decoder.Decode(&entry); err != nil {
				return false
			}
			entries = append(entries, entry)
		}
		_, err = decoder.Token()
		return err == nil
	})
	if !ok {
		return nil, false
	}
	return entries, true
}

// legacyParseStringArray 是 parseStringArray 的旧实现。
func legacyParseStringArray(raw []byte) ([]string, bool) {
	entries, ok := legacyParseJSONArray(raw)
	if !ok {
		return nil, false
	}
	values := make([]string, 0, len(entries))
	for _, entry := range entries {
		text, ok := legacyDecodeField(entry).Text()
		if !ok {
			return nil, false
		}
		values = append(values, text)
	}
	return values, true
}

// legacyDecodeDocument 是 decodeDocument 的旧实现。
func legacyDecodeDocument(raw []byte, parse func(*json.Decoder) bool) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if !parse(decoder) {
		return false
	}
	var extra json.RawMessage
	return errors.Is(decoder.Decode(&extra), io.EOF)
}

// legacyDecodeField 是 decodeField 的旧实现。
func legacyDecodeField(raw []byte) Field {
	var value any
	if !legacyDecodeDocument(raw, func(decoder *json.Decoder) bool {
		return decoder.Decode(&value) == nil
	}) {
		return OtherField()
	}
	switch typed := value.(type) {
	case nil:
		return NullField()
	case string:
		return StringField(typed)
	case json.Number:
		number, err := strconv.ParseFloat(typed.String(), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return OtherField()
		}
		return NumberField(number)
	case bool:
		return BoolField(typed)
	default:
		return OtherField()
	}
}

// legacyIntegerValue 是 integerValue 的旧实现。
func legacyIntegerValue(raw []byte) (int64, bool) {
	var value any
	if !legacyDecodeDocument(raw, func(decoder *json.Decoder) bool {
		return decoder.Decode(&value) == nil
	}) {
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := number.Int64()
	if err != nil {
		return 0, false
	}
	return parsed, true
}

// legacyMustString 是 mustString 的旧实现。
func legacyMustString(fields legacyObject, key string) (string, bool) {
	raw, ok := fields.lookup(key)
	if !ok {
		return "", false
	}
	return legacyDecodeField(raw).Text()
}

// legacyOptionalString 是 optionalString 的旧实现。
func legacyOptionalString(fields legacyObject, key, path string) (*string, error) {
	raw, ok := fields.lookup(key)
	if !ok {
		return nil, nil
	}
	value, isString := legacyDecodeField(raw).Text()
	if !isString {
		return nil, responseInvalid(path)
	}
	return &value, nil
}

// legacyOptionalInt64 是 optionalInt64 的旧实现。
func legacyOptionalInt64(fields legacyObject, key, path string) (*int64, error) {
	raw, ok := fields.lookup(key)
	if !ok {
		return nil, nil
	}
	value, isInt := legacyIntegerValue(raw)
	if !isInt {
		return nil, responseInvalid(path)
	}
	return &value, nil
}

// legacyOptionalBool 是 optionalBool 的旧实现。
func legacyOptionalBool(fields legacyObject, key, path string) (*bool, error) {
	raw, ok := fields.lookup(key)
	if !ok {
		return nil, nil
	}
	value, isBool := legacyDecodeField(raw).Boolean()
	if !isBool {
		return nil, responseInvalid(path)
	}
	return &value, nil
}

// legacySameStrings 是 sameStrings 的旧实现。
func legacySameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
