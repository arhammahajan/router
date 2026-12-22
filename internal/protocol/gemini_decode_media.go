// Gemini inlineData is validated and classified before destination admission.
package protocol

import (
	"encoding/json"
	"fmt"
	"strings"
)

// gdecValidateInlineMedia validates user inlineData before loss policy or
// I/O and returns the closed ordered content variant to bridge. A nil
// block with no error is a well-formed but unlisted media type; the caller
// records the existing diagnosed media loss. named reports a present valid
// displayName (image/audio: always a loss; PDF: only meaningful with
// filenameFallback). filenameFallback is true only for a PDF whose
// displayName is present but unsafe, where the block already carries the
// default filename and the caller must diagnose the fallback.
func gdecValidateInlineMedia(path string, raw json.RawMessage, lim Limits) (block *ContentBlock, named bool, filenameFallback bool, err *RouterError) {
	bad := func(msg string) *RouterError {
		return &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: msg}
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false, false, bad(fmt.Sprintf("'%s.inlineData' must be an object", path))
	}
	obj, rerr := gdecObject(m, gdecInlineDataKeys, path+".inlineData")
	if rerr != nil {
		return nil, false, false, &RouterError{Status: 400, Code: CodeInvalidRequest, Msg: rerr.Msg}
	}
	mimeRaw, okMime := obj["mimeType"]
	dataRaw, okData := obj["data"]
	if !okMime || isNull(mimeRaw) || !okData || isNull(dataRaw) {
		return nil, false, false, bad(fmt.Sprintf("'%s.inlineData' must set mimeType and data", path))
	}
	var mime, data string
	if err := json.Unmarshal(mimeRaw, &mime); err != nil || mime == "" {
		return nil, false, false, bad(fmt.Sprintf("'%s.inlineData.mimeType' must be a non-empty string", path))
	}
	if err := json.Unmarshal(dataRaw, &data); err != nil || data == "" {
		return nil, false, false, bad(fmt.Sprintf("'%s.inlineData.data' must be a non-empty string", path))
	}
	mime, data, rerr = validateInlinePayload(path+".inlineData.mimeType", path+".inlineData.data", mime, data, lim)
	if rerr != nil {
		return nil, false, false, rerr
	}
	var name string
	if display, present := obj["displayName"]; present && !isNull(display) {
		var valid bool
		if name, valid = decodeUnicodeString(display); !valid || name == "" {
			return nil, false, false, bad(fmt.Sprintf("'%s.inlineData.displayName' must be a non-empty string", path))
		}
		named = true
	}
	if imageAllow[mime] {
		return &ContentBlock{Kind: ContentKindImage, Image: ImageContent{MIME: mime, Data: data}}, named, false, nil
	}
	if format, ok := audioFormatByMIME[mime]; ok {
		return &ContentBlock{Kind: ContentKindAudio, Audio: AudioContent{Format: format, Data: data}}, named, false, nil
	}
	if mime == pdfMIME {
		filename := pdfDefaultFilename
		if named && pdfSafeFilename(name) {
			filename = name
		} else if named {
			filenameFallback = true
		}
		return &ContentBlock{Kind: ContentKindFile, File: FileContent{MIME: mime, Data: data, Filename: filename}}, named, filenameFallback, nil
	}
	return nil, named, false, nil
}

// gdecRemoteFile reads a fileData part naming a public image or PDF URL. A
// nil block is a reference only Gemini can read (Files API, Cloud Storage,
// YouTube) or a type nothing here bridges.
func gdecRemoteFile(path string, raw json.RawMessage) (*ContentBlock, *RouterError) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, invalidContent("'%s' must be an object", path)
	}
	obj, rerr := gdecObject(m, map[string]bool{"mimeType": true, "fileUri": true, "fileURI": true, "displayName": true}, path)
	if rerr != nil {
		return nil, rerr
	}
	mime, rerr := optionalString(path, obj, "mimeType")
	if rerr != nil {
		return nil, rerr
	}
	ref, rerr := optionalString(path, obj, "fileUri")
	if rerr != nil {
		return nil, rerr
	}
	if ref == "" {
		if ref, rerr = optionalString(path, obj, "fileURI"); rerr != nil {
			return nil, rerr
		}
	}
	if !isRemoteMediaURL(ref) || strings.Contains(ref, "generativelanguage.googleapis.com/") {
		return nil, nil
	}
	switch mime = strings.ToLower(mime); {
	case imageAllow[mime]:
		return &ContentBlock{Kind: ContentKindImage, Image: ImageContent{URL: ref}}, nil
	case mime == pdfMIME:
		return &ContentBlock{Kind: ContentKindFile, File: FileContent{MIME: pdfMIME, URL: ref}}, nil
	}
	return nil, nil
}

// gdecFunctionResponseMedia validates one functionResponse part and returns
// its media, or nil for a well-formed part nothing here bridges.
func gdecFunctionResponseMedia(path string, raw json.RawMessage, lim Limits) (*ContentBlock, *RouterError) {
	if rerr := gdecValidateFunctionResponsePart(path, raw); rerr != nil {
		return nil, rerr
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	part, rerr := gdecObject(m, gdecFunctionResponsePartKeys(), path)
	if rerr != nil {
		return nil, rerr
	}
	if v, ok := part["fileData"]; ok && !isNull(v) {
		return gdecRemoteFile(path+".fileData", v)
	}
	block, _, _, rerr := gdecValidateInlineMedia(path, part["inlineData"], lim)
	return block, rerr
}
