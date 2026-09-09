package nodeagent

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// imagePullReq/-Resp are the POST /api/v1/local/images/pull payload. This is
// the tail end of the image distribution chain: the manager fans a
// pre-pull of "<relay>:<port>/<repo>:<tag>" out to the node workers, each
// node's dockerd pulls it through its local /v2 relay entry, and a later tag
// cutover starts tasks from the local image store without crossing the tunnel.
type imagePullReq struct {
	Image string `json:"image"`
}

type imagePullResp struct {
	Node    string `json:"node"`
	Image   string `json:"image"`
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

// pullNodeTimeout bounds one dockerd pull so a hung layer transfer can't pin
// the HTTP handler forever (the caller's request context is the primary
// deadline; this is the backstop). A first pull of a large image over the
// tunnel legitimately runs for minutes.
const pullNodeTimeout = 30 * time.Minute

// pullImage POST /api/v1/local/images/pull
// 拉取一个镜像到本机 dockerd（docker pull）。镜像引用由管理端下发（含中继
// 端点前缀），本机经 daemon.json 指向的 /v2 中继端点拉取；鉴权由 server 侧
// 隧道代持（relay 凭据注入），节点侧匿名即可。
func (a *API) pullImage(w http.ResponseWriter, r *http.Request) {
	var req imagePullReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Image == "" {
		writeErr(w, http.StatusBadRequest, errEmpty("image"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), pullNodeTimeout)
	defer cancel()
	if err := a.cli.ImagePull(ctx, req.Image, ""); err != nil {
		writeJSON(w, http.StatusBadGateway, imagePullResp{
			Node: hostnameOr(""), Image: req.Image, OK: false, Message: err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, imagePullResp{Node: hostnameOr(""), Image: req.Image, OK: true})
}
