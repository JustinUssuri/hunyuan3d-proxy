package main

// Image-to-3D workflow endpoints for Concept Studio (/api/game3d/*):
//   1. POST /api/image3d/upload   — obtain COS STS via /game3d/resource/upload and PUT bytes to COS
//   2. POST /api/image3d/generate — submit single-image (image2geometry), multi-view (views2geometry),
//                                   or 5-view (5views2geometry), supporting v3.0/v3.1/v3.5-preview/v3.6
//   3. GET  /api/image3d/status   — poll a worksId via get_works_list and return normalized status + assets

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// imageUploadLimit caps incoming image uploads at 20 MiB.
const imageUploadLimit = 20 << 20

const defaultCOSUploadTimeout = 10 * time.Minute

func cosUploadTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("COS_UPLOAD_TIMEOUT_SECONDS"))
	if raw == "" {
		return defaultCOSUploadTimeout
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return defaultCOSUploadTimeout
	}
	return time.Duration(secs) * time.Second
}

// ViewsImage mirrors Concept Studio's viewsImage object (4-view or 8-view for v3.6).
type ViewsImage struct {
	FrontImageURL      string `json:"frontImageUrl,omitempty"`
	BackImageURL       string `json:"backImageUrl,omitempty"`
	LeftImageURL       string `json:"leftImageUrl,omitempty"`
	RightImageURL      string `json:"rightImageUrl,omitempty"`
	TopImageURL        string `json:"topImageUrl,omitempty"`
	BottomImageURL     string `json:"bottomImageUrl,omitempty"`
	FrontLeftImageURL  string `json:"frontLeftImageUrl,omitempty"`
	FrontRightImageURL string `json:"frontRightImageUrl,omitempty"`
}

func (v *ViewsImage) count() int {
	if v == nil {
		return 0
	}
	n := 0
	for _, s := range []string{
		v.FrontImageURL, v.BackImageURL, v.LeftImageURL, v.RightImageURL,
		v.TopImageURL, v.BottomImageURL, v.FrontLeftImageURL, v.FrontRightImageURL,
	} {
		if strings.TrimSpace(s) != "" {
			n++
		}
	}
	return n
}

func (v *ViewsImage) toMap() map[string]string {
	m := map[string]string{}
	if v == nil {
		return m
	}
	put := func(k, val string) {
		if s := strings.TrimSpace(val); s != "" {
			m[k] = s
		}
	}
	put("frontImageUrl", v.FrontImageURL)
	put("backImageUrl", v.BackImageURL)
	put("leftImageUrl", v.LeftImageURL)
	put("rightImageUrl", v.RightImageURL)
	put("topImageUrl", v.TopImageURL)
	put("bottomImageUrl", v.BottomImageURL)
	put("frontLeftImageUrl", v.FrontLeftImageURL)
	put("frontRightImageUrl", v.FrontRightImageURL)
	return m
}

// TextureOptions matches Concept Studio's v3.6 inline textureOptions payload.
type TextureOptions struct {
	TexRes         string `json:"texRes,omitempty"`         // "4K" | "2K"
	TexFmt         string `json:"texFmt,omitempty"`         // "jpeg" | "png"
	RemoveLighting *bool  `json:"removeLighting,omitempty"` // default true
	SeamLess       *bool  `json:"seamLess,omitempty"`       // default false
}

// Image3DRequest is the request body for POST /api/image3d/generate.
type Image3DRequest struct {
	SingleImage     string          `json:"singleImage,omitempty"`
	ViewsImage      *ViewsImage     `json:"viewsImage,omitempty"`
	DependOnWorksID string          `json:"dependOnWorksId,omitempty"`
	ModelVersion    string          `json:"modelVersion,omitempty"` // v3.0 | v3.1 | v3.5 | v3.5-preview | v3.6
	FaceCount       int             `json:"faceCount,omitempty"`
	APose           bool            `json:"apose,omitempty"`
	WorksType       *int            `json:"worksType,omitempty"`
	EnableTexture   *bool           `json:"enableTexture,omitempty"`
	TextureOptions  *TextureOptions `json:"textureOptions,omitempty"`
}

// imageUploadRequest is the JSON form accepted by POST /api/image3d/upload.
type imageUploadRequest struct {
	FileName    string `json:"fileName"`
	ImageBase64 string `json:"imageBase64"`
	ContentType string `json:"contentType,omitempty"`
}

// cosUploadTicket holds the STS credentials returned by /game3d/resource/upload.
type cosUploadTicket struct {
	Bucket              string `json:"bucket"`
	Region              string `json:"region"`
	EncryptTmpSecretID  string `json:"encryptTmpSecretId"`
	EncryptTmpSecretKey string `json:"encryptTmpSecretKey"`
	EncryptToken        string `json:"encryptToken"`
	StartTime           int64  `json:"startTime"`
	ExpireTime          int64  `json:"expireTime"`
	ResourceURL         string `json:"resourceUrl"`
	Location            string `json:"location"`
}

// Test seams for offline unit testing without touching upstream or COS.
var (
	imageUploadTicketCall = func(s *Server, r *http.Request, fileName string) (interface{}, int, error) {
		return s.callUpstreamJSON(r, http.MethodPost, ModeConcept,
			"/api/game3d/resource/upload", map[string]interface{}{"fileName": fileName})
	}
	cosPutCall        = uploadToCOS
	imageGenerateCall = func(s *Server, r *http.Request, path string, payload map[string]interface{}) (interface{}, int, error) {
		return s.callUpstreamJSON(r, http.MethodPost, ModeConcept, path, payload)
	}
	imageWorksQueryCall = func(s *Server, r *http.Request, worksID string) string {
		body, _ := json.Marshal(map[string]interface{}{
			"worksPipeline": 0,
			"worksIds":      []string{worksID},
			"requestId":     "go" + randomNonce(12),
		})
		return s.callUpstreamRaw(r, http.MethodPost, ModeConcept,
			"/api/game3d/general_info/get_works_list", body)
	}
)

// HandleImage3DUpload POST /api/image3d/upload
// Accepts multipart/form-data (field "file") or JSON ({fileName, imageBase64, contentType?}).
func (s *Server) HandleImage3DUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}

	fileName, data, contentType, err := parseUploadInput(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(data) == 0 {
		writeErr(w, http.StatusBadRequest, "image payload is empty")
		return
	}
	if fileName == "" {
		fileName = "image" + extForContentType(contentType)
	}
	if contentType == "" {
		contentType = http.DetectContentType(data)
	}

	raw, code, uerr := imageUploadTicketCall(s, r, fileName)
	if uerr != nil {
		writeErr(w, http.StatusBadGateway, "upstream upload ticket error: "+uerr.Error())
		return
	}
	if code < 200 || code >= 300 {
		writeErr(w, statusOrBadGateway(code), fmt.Sprintf("upstream /game3d/resource/upload HTTP %d: %s", code, compactBody(raw)))
		return
	}
	ticket, err := parseCOSTicket(raw)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}

	if err := cosPutCall(ticket, contentType, data); err != nil {
		writeErr(w, http.StatusBadGateway, "COS upload failed: "+err.Error())
		return
	}

	writeOKMode(w, ModeConcept, map[string]interface{}{
		"url":         ticket.ResourceURL,
		"resourceUrl": ticket.ResourceURL,
		"bucket":      ticket.Bucket,
		"region":      ticket.Region,
		"location":    ticket.Location,
		"fileName":    fileName,
		"bytes":       len(data),
		"contentType": contentType,
	})
}

// HandleImage3DGenerate POST /api/image3d/generate
// Submits single-image (image2geometry), multi-view (views2geometry), or 5-view (5views2geometry).
func (s *Server) HandleImage3DGenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var req Image3DRequest
	if err := readJSONBody(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	single := strings.TrimSpace(req.SingleImage)
	viewsCount := req.ViewsImage.count()
	if single == "" && viewsCount == 0 {
		writeErr(w, http.StatusBadRequest, "provide singleImage or viewsImage (at least 2 views with frontImageUrl)")
		return
	}
	if viewsCount > 0 {
		if viewsCount < 2 {
			writeErr(w, http.StatusBadRequest, "viewsImage requires at least 2 view URLs")
			return
		}
		if strings.TrimSpace(req.ViewsImage.FrontImageURL) == "" {
			writeErr(w, http.StatusBadRequest, "viewsImage.frontImageUrl is required")
			return
		}
	}

	version := strings.TrimSpace(req.ModelVersion)
	if version == "" {
		version = "v3.1"
	}
	faceCount := req.FaceCount
	if faceCount <= 0 {
		faceCount = 500000
	}

	requestID := "go" + randomNonce(12)
	payload := map[string]interface{}{
		"modelVersion": version,
		"faceCount":    faceCount,
		"requestId":    requestID,
	}
	if req.WorksType != nil {
		payload["worksType"] = *req.WorksType
	}
	if req.APose {
		payload["apose"] = true
	}
	if dep := strings.TrimSpace(req.DependOnWorksID); dep != "" {
		payload["dependOnWorksId"] = dep
	}

	// v3.6 supports inline PBR texture options directly in the geometry request.
	if req.EnableTexture != nil {
		payload["enableTexture"] = *req.EnableTexture
	} else if strings.EqualFold(version, "v3.6") {
		payload["enableTexture"] = true
	}
	if req.TextureOptions != nil {
		opts := map[string]interface{}{}
		if req.TextureOptions.TexRes != "" {
			opts["texRes"] = req.TextureOptions.TexRes
		}
		if req.TextureOptions.TexFmt != "" {
			opts["texFmt"] = req.TextureOptions.TexFmt
		}
		if req.TextureOptions.RemoveLighting != nil {
			opts["removeLighting"] = *req.TextureOptions.RemoveLighting
		}
		if req.TextureOptions.SeamLess != nil {
			opts["seamLess"] = *req.TextureOptions.SeamLess
		}
		if len(opts) > 0 {
			payload["textureOptions"] = opts
		}
	}

	var upstreamPath string
	switch {
	case single != "" && viewsCount > 0:
		upstreamPath = "/api/game3d/geometry_generation/5views2geometry"
		payload["singleImage"] = single
		payload["viewsImage"] = req.ViewsImage.toMap()
	case viewsCount > 0:
		upstreamPath = "/api/game3d/geometry_generation/views2geometry"
		payload["viewsImage"] = req.ViewsImage.toMap()
	default:
		upstreamPath = "/api/game3d/geometry_generation/image2geometry"
		payload["singleImage"] = single
	}

	raw, code, err := imageGenerateCall(s, r, upstreamPath, payload)
	out := map[string]interface{}{
		"requestId":    requestID,
		"upstream":     upstreamPath,
		"modelVersion": version,
		"faceCount":    faceCount,
		"status":       code,
		"payload":      payload,
		"body":         raw,
	}
	if err != nil {
		out["error"] = err.Error()
	}
	if wid := extractWorksID(raw); wid != "" {
		out["worksId"] = wid
		out["hint"] = "轮询 GET /api/image3d/status?worksId=" + url.QueryEscape(wid) +
			"；若非 v3.6 内联纹理，几何完成后再调 POST /api/text3d/texture"
	}
	writeOKMode(w, ModeConcept, out)
}

// HandleImage3DStatus GET /api/image3d/status?worksId=...
// Queries get_works_list for the given worksId and returns normalized status + asset URLs.
func (s *Server) HandleImage3DStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET required")
		return
	}
	worksID := strings.TrimSpace(r.URL.Query().Get("worksId"))
	if worksID == "" {
		writeErr(w, http.StatusBadRequest, "worksId query parameter is required")
		return
	}

	full := imageWorksQueryCall(s, r, worksID)
	list := extractWorksList(full)
	var found map[string]interface{}
	for _, item := range list {
		if asString(item["worksId"]) == worksID {
			found = item
			break
		}
	}
	if found == nil {
		writeErrMode(w, http.StatusNotFound, ModeConcept, "worksId not found in upstream get_works_list: "+worksID)
		return
	}

	assets := map[string]string{}
	if single := asString(found["singleImage"]); strings.HasPrefix(single, "http") {
		assets["singleImage"] = single
	}

	var errMsg string
	var errCode interface{}
	if mi, ok := found["modelInfo"].(map[string]interface{}); ok {
		errMsg = asString(mi["errorMsg"])
		errCode = mi["errorCode"]
		flattenURLMap("", mi, assets)
	}

	primaryModel := firstURL(assets,
		"texturePaintingRsp.glbUrl",
		"geometryGenerationRsp.texturePaintingRsp.glbUrl",
		"texturePaintingRsp.fbxUrl",
		"geometryGenerationRsp.texturePaintingRsp.fbxUrl",
		"geometryGenerationRsp.glbUrl",
		"geometryGenerationRsp.fbxUrl",
		"modelInfo.glbUrl",
		"glbUrl",
	)
	previewURL := firstURL(assets,
		"texturePaintingRsp.imageUrl",
		"geometryGenerationRsp.texturePaintingRsp.imageUrl",
		"geometryGenerationRsp.imageUrl",
		"conceptDesignRsp.imageUrl",
		"singleImage",
	)
	hasTexture := assets["texturePaintingRsp.glbUrl"] != "" ||
		assets["texturePaintingRsp.pbrImageUrl"] != "" ||
		assets["geometryGenerationRsp.texturePaintingRsp.glbUrl"] != "" ||
		assets["geometryGenerationRsp.texturePaintingRsp.pbrImageUrl"] != ""

	writeOKMode(w, ModeConcept, map[string]interface{}{
		"worksId":         worksID,
		"status":          detailedPipelineStatus(found["pipelineStatus"], found["status"]),
		"pipelineStatus":  found["pipelineStatus"],
		"worksPipeline":   found["worksPipeline"],
		"aheadTaskNum":    found["aheadTaskNum"],
		"modelVersion":    found["modelVersion"],
		"model":           found["model"],
		"errorCode":       errCode,
		"errorMsg":        errMsg,
		"hasTexture":      hasTexture,
		"primaryModelUrl": primaryModel,
		"previewUrl":      previewURL,
		"assets":          assets,
		"createdAt":       found["createdAt"],
		"updatedAt":       found["updatedAt"],
	})
}

// extractWorksID extracts worksId from either {data:{worksId}} (real upstream)
// or {worksId} (simplified stub shape).
func extractWorksID(raw interface{}) string {
	m, ok := raw.(map[string]interface{})
	if !ok {
		return ""
	}
	if wid := asString(m["worksId"]); wid != "" {
		return wid
	}
	if data, ok := m["data"].(map[string]interface{}); ok {
		return asString(data["worksId"])
	}
	return ""
}

func detailedPipelineStatus(ps, st interface{}) string {
	switch asString(ps) {
	case "0":
		return "pending"
	case "1":
		return "processing"
	case "2":
		if e := asString(st); e == "3" || strings.EqualFold(e, "failed") {
			return "failed"
		}
		return "success"
	case "3":
		return "failed"
	case "4":
		return "canceled"
	case "5":
		return "deleted"
	}
	return pipelineStatusName(ps, st)
}

func parseUploadInput(r *http.Request) (fileName string, data []byte, contentType string, err error) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(imageUploadLimit); err != nil {
			return "", nil, "", fmt.Errorf("invalid multipart form: %w", err)
		}
		file, hdr, ferr := r.FormFile("file")
		if ferr != nil {
			return "", nil, "", fmt.Errorf("multipart field 'file' is required: %w", ferr)
		}
		defer file.Close()
		b, rerr := io.ReadAll(io.LimitReader(file, imageUploadLimit+1))
		if rerr != nil {
			return "", nil, "", fmt.Errorf("read uploaded file: %w", rerr)
		}
		if len(b) > imageUploadLimit {
			return "", nil, "", fmt.Errorf("file exceeds %d bytes limit", imageUploadLimit)
		}
		name := ""
		ctype := ""
		if hdr != nil {
			name = path.Base(strings.TrimSpace(hdr.Filename))
			ctype = hdr.Header.Get("Content-Type")
		}
		return name, b, ctype, nil
	}

	rawBody, rerr := io.ReadAll(io.LimitReader(r.Body, imageUploadLimit+1))
	if rerr != nil {
		return "", nil, "", fmt.Errorf("read body: %w", rerr)
	}
	if len(rawBody) == 0 {
		return "", nil, "", fmt.Errorf("send multipart/form-data (file) or JSON {fileName, imageBase64}")
	}
	var req imageUploadRequest
	if jerr := json.Unmarshal(rawBody, &req); jerr != nil {
		return "", nil, "", fmt.Errorf("invalid JSON: %w", jerr)
	}
	b64 := strings.TrimSpace(req.ImageBase64)
	if b64 == "" {
		return "", nil, "", fmt.Errorf("imageBase64 is required")
	}
	detectedCT := strings.TrimSpace(req.ContentType)
	if strings.HasPrefix(b64, "data:") {
		if comma := strings.Index(b64, ","); comma > 0 {
			meta := b64[5:comma]
			if semi := strings.Index(meta, ";"); semi > 0 && detectedCT == "" {
				detectedCT = meta[:semi]
			}
			b64 = b64[comma+1:]
		}
	}
	decoded, derr := base64.StdEncoding.DecodeString(b64)
	if derr != nil {
		decoded, derr = base64.RawStdEncoding.DecodeString(b64)
		if derr != nil {
			return "", nil, "", fmt.Errorf("invalid base64 image: %w", derr)
		}
	}
	return path.Base(strings.TrimSpace(req.FileName)), decoded, detectedCT, nil
}

func extForContentType(ct string) string {
	switch strings.ToLower(strings.TrimSpace(ct)) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	default:
		return ".png"
	}
}

func parseCOSTicket(raw interface{}) (*cosUploadTicket, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("marshal upload ticket: %w", err)
	}
	var env struct {
		ErrNo  int              `json:"errNo"`
		ErrMsg string           `json:"errMsg"`
		Data   *cosUploadTicket `json:"data"`
	}
	if err := json.Unmarshal(b, &env); err == nil {
		if env.ErrNo != 0 {
			return nil, fmt.Errorf("upstream /game3d/resource/upload errNo=%d: %s", env.ErrNo, env.ErrMsg)
		}
		if env.Data != nil && env.Data.Bucket != "" {
			return env.Data, nil
		}
	}
	var direct cosUploadTicket
	if err := json.Unmarshal(b, &direct); err == nil && direct.Bucket != "" {
		return &direct, nil
	}
	return nil, fmt.Errorf("upstream /game3d/resource/upload missing COS ticket fields: %s", compactBody(raw))
}

// uploadToCOS performs a signed COS V5 PUT using temporary STS credentials.
func uploadToCOS(ticket *cosUploadTicket, contentType string, data []byte) error {
	if ticket == nil || ticket.Bucket == "" || ticket.Region == "" || ticket.Location == "" {
		return fmt.Errorf("incomplete COS ticket")
	}
	if ticket.EncryptTmpSecretID == "" || ticket.EncryptTmpSecretKey == "" {
		return fmt.Errorf("COS ticket missing temporary credentials")
	}

	host := fmt.Sprintf("%s.cos.%s.myqcloud.com", ticket.Bucket, ticket.Region)
	uriPath := "/" + strings.TrimPrefix(ticket.Location, "/")
	targetURL := "https://" + host + uriPath

	start := ticket.StartTime
	expire := ticket.ExpireTime
	now := time.Now().Unix()
	if start <= 0 {
		start = now - 60
	}
	if expire <= start {
		expire = now + 600
	}
	auth := cosV5Authorization(
		ticket.EncryptTmpSecretID,
		ticket.EncryptTmpSecretKey,
		http.MethodPut,
		uriPath,
		host,
		start,
		expire,
	)

	req, err := http.NewRequest(http.MethodPut, targetURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Host", host)
	req.Header.Set("Authorization", auth)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if ticket.EncryptToken != "" {
		req.Header.Set("x-cos-security-token", ticket.EncryptToken)
	}

	client := &http.Client{Timeout: cosUploadTimeout()}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("COS PUT HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return nil
}

// cosV5Authorization builds the Tencent COS V5 SHA1 Authorization header.
func cosV5Authorization(secretID, secretKey, method, uriPath, host string, startTime, expireTime int64) string {
	keyTime := strconv.FormatInt(startTime, 10) + ";" + strconv.FormatInt(expireTime, 10)
	signKey := hmacSHA1Hex(secretKey, keyTime)

	httpString := strings.ToLower(method) + "\n" +
		uriPath + "\n\n" +
		"host=" + url.QueryEscape(strings.ToLower(host)) + "\n"
	sha1HTTP := sha1Hex(httpString)
	stringToSign := "sha1\n" + keyTime + "\n" + sha1HTTP + "\n"
	signature := hmacSHA1Hex(signKey, stringToSign)

	return fmt.Sprintf(
		"q-sign-algorithm=sha1&q-ak=%s&q-sign-time=%s&q-key-time=%s&q-header-list=host&q-url-param-list=&q-signature=%s",
		secretID, keyTime, keyTime, signature,
	)
}

func hmacSHA1Hex(key, msg string) string {
	mac := hmac.New(sha1.New, []byte(key))
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func statusOrBadGateway(code int) int {
	if code >= 400 && code < 600 {
		return code
	}
	return http.StatusBadGateway
}

func compactBody(raw interface{}) string {
	b, err := json.Marshal(raw)
	if err != nil {
		return fmt.Sprint(raw)
	}
	s := string(b)
	if len(s) > 240 {
		return s[:240] + "..."
	}
	return s
}

func flattenURLMap(prefix string, m map[string]interface{}, out map[string]string) {
	for k, v := range m {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		switch val := v.(type) {
		case string:
			if strings.HasPrefix(val, "http") {
				if _, exists := out[key]; !exists {
					out[key] = val
				}
			}
		case map[string]interface{}:
			flattenURLMap(key, val, out)
		}
	}
}
