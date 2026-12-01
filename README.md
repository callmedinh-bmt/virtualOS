# VirtualOS

Trình quản lý máy ảo kiểu Proxmox VE, chạy VM bằng **QEMU**, giao diện bằng [gogpu/ui](https://github.com/gogpu/ui) (pure Go, không CGO).

## Chạy

```bash
go run ./cmd/virtualos
```

Nếu máy chưa có QEMU, app hiện banner **Install QEMU** (Windows: winget, dự phòng tải installer; Linux: apt/dnf/pacman; macOS: brew).
Không có GPU: `GOGPU_RENDER_MODE=cpu go run ./cmd/virtualos`.

## Cấu hình (xem `.env.example`)

| Biến | Ý nghĩa |
|---|---|
| `VIRTUALOS_DATA_DIR` | Cấu hình VM, disk, log (mặc định thư mục config của OS) |
| `VIRTUALOS_QEMU_DIR` | Thư mục QEMU riêng của app |
| `VIRTUALOS_LOG_LEVEL` | debug / info / warn / error |

## Cấu trúc

- `internal/model` interface dùng chung (Store, Backend, Service)
- `internal/qemu` backend QEMU (args, QMP, snapshot, cài đặt)
- `internal/store`, `internal/service`, `internal/host`, `internal/config`, `internal/logx`
- `internal/ui` giao diện gogpu/ui (+ `ui/fake` service giả để dev UI)
- `cmd/virtualos` entrypoint và wiring

## Chức năng hiện có

Tạo/sửa/clone/xóa VM (wizard như Proxmox), Start/Shutdown/Stop/Pause/Reset, snapshot (qcow2), dashboard CPU/RAM/Disk host, Tasks log, NAT + port-forward, tự cài QEMU.
