package main

import (
	"fmt"
	"log/slog"

	"virtualos/internal/config"
	"virtualos/internal/host"
	"virtualos/internal/model"
	"virtualos/internal/qemu"
	"virtualos/internal/service"
	"virtualos/internal/store"
)

// newService wires the real store, QEMU backend and host monitor into the Service.
func newService(cfg config.Config, log *slog.Logger) (model.Service, error) {
	st, err := store.NewJSONStore(cfg.VMsDir(), log.With("module", "store"))
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	be := qemu.New(qemu.Options{
		DataDir: cfg.DataDir,
		QEMUDir: cfg.QEMUDir,
		Logger:  log.With("module", "qemu"),
	})
	svc, err := service.New(service.Deps{
		Store:   st,
		Backend: be,
		Host:    host.New(cfg.DataDir, log.With("module", "host")),
		Logger:  log.With("module", "service"),
		DataDir: cfg.DataDir,
	})
	if err != nil {
		return nil, fmt.Errorf("create service: %w", err)
	}
	return svc, nil
}
