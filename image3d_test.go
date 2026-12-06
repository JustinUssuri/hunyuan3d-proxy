package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func imageTestServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("PROXY_QUIET", "1")
	srv, err := NewServer(Config{Port: "0", DataDir: t.TempDir(), Upstream: DefaultUpstream})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv
}

func TestImage3DUploadJSONAndMultipart(t *testing.T) {
	srv := imageTestServer(t)

	var gotFileName string
	var gotCOSBucket string
	var gotCOSBytes []byte
	var gotCOSCT string

	prevTicket := imageUploadTicketCall
	prevCOS := cosPutCall
	defer func() {
		imageUploadTicketCall = prevTicket
		cosPutCall = prevCOS
	}()

	imageUploadTicketCall = func(_ *Server, _ *http.Request, fileName string) (interface{}, int, error) {
		gotFileName = fileName
		return map[string]interface{}{
			"errNo":  0,
			"errMsg": "success",
			"data": map[string]interface{}{
				"bucket":              "test-bucket-1250000000",
				"region":              "ap-guangzhou",
				"encryptTmpSecretId":  "AKIDTEST",
				"encryptTmpSecretKey": "SECRETKEYTEST",
				"encryptToken":        "TOKENTEST",
				"startTime":           1700000000,
				"expireTime":          1700003600,
				"location":            "3dgame/upload/front.png",
				"resourceUrl":         "https://cdn.example.com/3dgame/upload/front.png",
			},
		}, 200, nil
	}
	cosPutCall = func(ticket *cosUploadTicket, contentType string, data []byte) error {
		gotCOSBucket = ticket.Bucket
		gotCOSCT = contentType
		gotCOSBytes = append([]byte(nil), data...)
		return nil
	}

	// 1. JSON base64 (data URI) upload
	pngSample := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	b64 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngSample)
	req := httptest.NewRequest(http.MethodPost, "/api/image3d/upload",
		strings.NewReader(`{"fileName":"front.png","imageBase64":"`+b64+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.HandleImage3DUpload(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("JSON upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotFileName != "front.png" || gotCOSBucket != "test-bucket-1250000000" || gotCOSCT != "image/png" {
		t.Fatalf("unexpected upload params: file=%q bucket=%q ct=%q", gotFileName, gotCOSBucket, gotCOSCT)
	}
	if !bytes.Equal(gotCOSBytes, pngSample) {
		t.Fatalf("uploaded bytes mismatch: got %x want %x", gotCOSBytes, pngSample)
	}
	env := decodeEnvelope(t, rec)
	d := dataMap(t, env)
	if d["url"] != "https://cdn.example.com/3dgame/upload/front.png" {
		t.Fatalf("url = %v", d["url"])
	}

	// 2. Multipart form upload
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "back.jpg")
	if err != nil {
		t.Fatal(err)
	}
	jpgSample := []byte("\xff\xd8\xff\xe0fake-jpg")
	_, _ = fw.Write(jpgSample)
	_ = mw.Close()

	mreq := httptest.NewRequest(http.MethodPost, "/api/image3d/upload", &buf)
	mreq.Header.Set("Content-Type", mw.FormDataContentType())
	mrec := httptest.NewRecorder()
	srv.HandleImage3DUpload(mrec, mreq)
	if mrec.Code != http.StatusOK {
		t.Fatalf("multipart upload status=%d body=%s", mrec.Code, mrec.Body.String())
	}
	if gotFileName != "back.jpg" {
		t.Fatalf("multipart fileName=%q, want back.jpg", gotFileName)
	}
	if !bytes.Equal(gotCOSBytes, jpgSample) {
		t.Fatalf("multipart bytes mismatch")
	}
}

func TestCOSV5AuthorizationFormat(t *testing.T) {
	auth := cosV5Authorization("AKID123", "KEY456", http.MethodPut, "/3dgame/upload/a.png", "b.cos.ap-guangzhou.myqcloud.com", 1700000000, 1700000600)
	for _, want := range []string{
		"q-sign-algorithm=sha1",
		"q-ak=AKID123",
		"q-sign-time=1700000000;1700000600",
		"q-key-time=1700000000;1700000600",
		"q-header-list=host",
		"q-signature=",
	} {
		if !strings.Contains(auth, want) {
			t.Fatalf("COS auth missing %q: %s", want, auth)
		}
	}
}

func TestImage3DGenerateRoutingAndValidation(t *testing.T) {
	srv := imageTestServer(t)

	prevGen := imageGenerateCall
	defer func() { imageGenerateCall = prevGen }()

	var gotPath string
	var gotPayload map[string]interface{}
	imageGenerateCall = func(_ *Server, _ *http.Request, p string, payload map[string]interface{}) (interface{}, int, error) {
		gotPath = p
		gotPayload = payload
		return map[string]interface{}{
			"errNo":  0,
			"errMsg": "success",
			"data":   map[string]interface{}{"worksId": "work-img-123"},
		}, 200, nil
	}

	// Validation: empty
	rec := httptest.NewRecorder()
	srv.HandleImage3DGenerate(rec, httptest.NewRequest(http.MethodPost, "/api/image3d/generate", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty body status=%d, want 400", rec.Code)
	}

	// Validation: views without frontImageUrl
	rec = httptest.NewRecorder()
	srv.HandleImage3DGenerate(rec, httptest.NewRequest(http.MethodPost, "/api/image3d/generate",
		strings.NewReader(`{"viewsImage":{"backImageUrl":"https://a/b.png","leftImageUrl":"https://a/l.png"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing frontImageUrl status=%d, want 400", rec.Code)
	}

	// 1. Single image → image2geometry
	rec = httptest.NewRecorder()
	srv.HandleImage3DGenerate(rec, httptest.NewRequest(http.MethodPost, "/api/image3d/generate",
		strings.NewReader(`{"singleImage":"https://cdn/front.png","modelVersion":"v3.1","faceCount":300000}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("single image status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/api/game3d/geometry_generation/image2geometry" {
		t.Fatalf("single image path=%q", gotPath)
	}
	if gotPayload["singleImage"] != "https://cdn/front.png" {
		t.Fatalf("singleImage=%v", gotPayload["singleImage"])
	}
	d := dataMap(t, decodeEnvelope(t, rec))
	if d["worksId"] != "work-img-123" {
		t.Fatalf("worksId=%v, want work-img-123 (extracted from nested data)", d["worksId"])
	}

	// 2. Multi-view v3.6 → views2geometry with inline enableTexture=true
	rec = httptest.NewRecorder()
	srv.HandleImage3DGenerate(rec, httptest.NewRequest(http.MethodPost, "/api/image3d/generate",
		strings.NewReader(`{"modelVersion":"v3.6","viewsImage":{"frontImageUrl":"https://cdn/f.png","backImageUrl":"https://cdn/b.png"}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("multi-view status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/api/game3d/geometry_generation/views2geometry" {
		t.Fatalf("multi-view path=%q", gotPath)
	}
	if gotPayload["enableTexture"] != true {
		t.Fatalf("v3.6 enableTexture=%v, want true", gotPayload["enableTexture"])
	}

	// 3. Single + views → 5views2geometry
	rec = httptest.NewRecorder()
	srv.HandleImage3DGenerate(rec, httptest.NewRequest(http.MethodPost, "/api/image3d/generate",
		strings.NewReader(`{"singleImage":"https://cdn/s.png","viewsImage":{"frontImageUrl":"https://cdn/f.png","backImageUrl":"https://cdn/b.png"}}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("5views status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/api/game3d/geometry_generation/5views2geometry" {
		t.Fatalf("5views path=%q", gotPath)
	}
}

func TestImage3DStatusPrefersTexturedGLB(t *testing.T) {
	srv := imageTestServer(t)

	prevQuery := imageWorksQueryCall
	defer func() { imageWorksQueryCall = prevQuery }()

	imageWorksQueryCall = func(_ *Server, _ *http.Request, worksID string) string {
		return `{"errNo":200001,"errMsg":"ignored"} ` +
			`{"errNo":0,"errMsg":"success","data":{"list":[{` +
			`"worksId":"` + worksID + `",` +
			`"worksPipeline":6,"pipelineStatus":2,"aheadTaskNum":0,"modelVersion":"v3.6",` +
			`"singleImage":"https://cdn/input.png",` +
			`"modelInfo":{` +
			`"geometryGenerationRsp":{"glbUrl":"https://cdn/white.glb","fbxUrl":"https://cdn/white.fbx"},` +
			`"texturePaintingRsp":{"glbUrl":"https://cdn/textured.glb","pbrImageUrl":"https://cdn/base.png","imageUrl":"https://cdn/preview.png"}` +
			`}}]}}`
	}

	rec := httptest.NewRecorder()
	srv.HandleImage3DStatus(rec, httptest.NewRequest(http.MethodGet, "/api/image3d/status?worksId=work-img-123", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	d := dataMap(t, decodeEnvelope(t, rec))
	if d["status"] != "success" {
		t.Fatalf("status=%v, want success", d["status"])
	}
	if d["hasTexture"] != true {
		t.Fatalf("hasTexture=%v, want true", d["hasTexture"])
	}
	if d["primaryModelUrl"] != "https://cdn/textured.glb" {
		t.Fatalf("primaryModelUrl=%v, want textured.glb", d["primaryModelUrl"])
	}
	if d["previewUrl"] != "https://cdn/preview.png" {
		t.Fatalf("previewUrl=%v, want preview.png", d["previewUrl"])
	}
}

func TestImage3DStatusPrefersNestedV36TexturedGLB(t *testing.T) {
	srv := imageTestServer(t)

	prevQuery := imageWorksQueryCall
	defer func() { imageWorksQueryCall = prevQuery }()

	imageWorksQueryCall = func(_ *Server, _ *http.Request, worksID string) string {
		return `{"errNo":0,"errMsg":"success","data":{"list":[{` +
			`"worksId":"` + worksID + `",` +
			`"worksPipeline":2,"pipelineStatus":2,"modelVersion":"v3.6",` +
			`"modelInfo":{` +
			`"geometryGenerationRsp":{` +
			`"glbUrl":"https://cdn/white.glb","fbxUrl":"https://cdn/white.fbx",` +
			`"texturePaintingRsp":{"glbUrl":"https://cdn/v36-textured.glb","pbrImageUrl":"https://cdn/pbr.jpg","imageUrl":"https://cdn/tex-preview.png"}` +
			`}}}]}}`
	}

	rec := httptest.NewRecorder()
	srv.HandleImage3DStatus(rec, httptest.NewRequest(http.MethodGet, "/api/image3d/status?worksId=work-v36-1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	d := dataMap(t, decodeEnvelope(t, rec))
	if d["hasTexture"] != true {
		t.Fatalf("hasTexture=%v, want true for nested v3.6 texturePaintingRsp", d["hasTexture"])
	}
	if d["primaryModelUrl"] != "https://cdn/v36-textured.glb" {
		t.Fatalf("primaryModelUrl=%v, want v36-textured.glb", d["primaryModelUrl"])
	}
	if d["previewUrl"] != "https://cdn/tex-preview.png" {
		t.Fatalf("previewUrl=%v, want tex-preview.png", d["previewUrl"])
	}
}

func TestTextureExtractsNestedDataWorksID(t *testing.T) {
	srv := imageTestServer(t)
	prevSubmit := textureCall
	defer func() { textureCall = prevSubmit }()

	textureCall = func(_ *Server, _ *http.Request, _ string, _ map[string]interface{}) (interface{}, int, error) {
		return map[string]interface{}{
			"errNo":  0,
			"errMsg": "success",
			"data":   map[string]interface{}{"worksId": "tex-nested-99"},
		}, 200, nil
	}

	rec := postTexture(t, srv, `{"fbxUrl":"https://cdn/x.fbx","imageUrl":"https://cdn/p.png","method":"image"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var env map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	d := dataMap(t, env)
	if d["worksId"] != "tex-nested-99" {
		t.Fatalf("worksId=%v, want tex-nested-99", d["worksId"])
	}
}

func TestCOSUploadTimeoutConfig(t *testing.T) {
	t.Setenv("COS_UPLOAD_TIMEOUT_SECONDS", "")
	if got := cosUploadTimeout(); got != defaultCOSUploadTimeout {
		t.Fatalf("default cosUploadTimeout()=%v, want %v", got, defaultCOSUploadTimeout)
	}

	t.Setenv("COS_UPLOAD_TIMEOUT_SECONDS", "420")
	if got := cosUploadTimeout(); got != 420*time.Second {
		t.Fatalf("override cosUploadTimeout()=%v, want 420s", got)
	}

	for _, bad := range []string{"0", "-5", "abc"} {
		t.Setenv("COS_UPLOAD_TIMEOUT_SECONDS", bad)
		if got := cosUploadTimeout(); got != defaultCOSUploadTimeout {
			t.Fatalf("invalid %q cosUploadTimeout()=%v, want %v", bad, got, defaultCOSUploadTimeout)
		}
	}
}
