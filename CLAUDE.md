# VirtualOS

Go 1.27, module `github.com/callmedinh-bmt/virtualOS`. UI: gogpu/ui (CGO_ENABLED=0). VM: QEMU.

- Interface chung ở `internal/model/model.go`; các package khác chỉ phụ thuộc model. `internal/service` không import `internal/qemu`; `internal/ui` chỉ dùng `model.Service`.
- Dev UI không cần QEMU: dùng `internal/ui/fake`.
- Build/test: `go build ./... && go vet ./... && go test ./... -count=1`.
- gogpu/ui: `core/dialog` không dùng được cho form (xem `internal/ui/app.go` modalWidget); text signal khởi tạo dùng `" "` thay vì rỗng.
