package main

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
)

// Exercise the same daemon blob and ACP attachment path as a clipboard paste,
// without modifying the operator's clipboard or any installed session.
func (s *smoke) pastedImages() {
	session, runtime := uuid(), uuid()
	need(s.waku.rpc(obj{"type": "start", "options": s.options("ask", "smoke-local", nil)}, session, runtime)["type"] == "started", "image runtime failed to start")
	s.waku.event(runtime, "connected", nil, nil)
	var attachments []any
	var pngData bytes.Buffer
	for i, name := range []string{"image-1.png", "image-2.png"} {
		img := image.NewNRGBA(image.Rect(0, 0, 8+i, 6))
		img.Set(0, 0, color.NRGBA{G: 200, A: 255})
		pngData.Reset()
		must(png.Encode(&pngData, img))
		stored := s.waku.rpc(obj{"type": "storeBlob", "mimeType": "image/png", "bytes": pngData.Bytes()})
		need(stored["type"] == "blobStored" && below(str(stored["path"]), s.root), "invalid clipboard image storage")
		attachments = append(attachments, obj{"path": stored["path"], "mention": name, "name": name, "is_dir": false, "is_image": true, "blob_reference": stored["reference"]})
	}
	for i, destination := range []string{"粘贴/截图.jpg", "粘贴/原图.png"} {
		marker, callID := s.fake.plan("save_session_image", obj{"path": destination, "image_index": 2})
		start := s.fake.count()
		req := obj{"type": "prompt", "prompt": marker + ": Save the second pasted image as " + destination, "turnId": uuid(), "messageId": uuid()}
		if i == 0 {
			req["type"], req["attachments"] = "promptWithAttachments", attachments
		}
		s.waku.rpc(req, session, runtime)
		count := 0
		finished := object(s.waku.event(runtime, "turnFinished", nil, func(p obj) {
			count++
			need(count == 1 && !exists(filepath.Join(s.workspace, destination)), "unexpected approval or early image write")
			s.respond(session, runtime, p, "allow_once")
		}))
		need(finished["success"] == true && count == 1, "image turn or approval failed: %v", finished)
		requests := s.fake.since(start)
		request := history(requests, marker, false)
		need(strings.Contains(string(jsonBytes(request["tools"])), `"name":"save_session_image"`), "image save tool not offered")
		need(toolResult(requests, callID) != nil, "image tool result missing")
		out, err := os.ReadFile(filepath.Join(s.workspace, destination))
		must(err)
		if i == 0 {
			img, err := jpeg.Decode(bytes.NewReader(out))
			must(err)
			need(img.Bounds() == image.Rect(0, 0, 9, 6), "wrong pasted image selected")
		} else {
			need(bytes.Equal(out, pngData.Bytes()), "follow-up save changed original image")
		}
	}
	s.waku.rpc(obj{"type": "closeSession"}, session, runtime)
	s.log("Pasted images saved through Waku and ACP with approval", obj{"second_image": true, "jpeg_conversion": true, "follow_up_png": true})
}
