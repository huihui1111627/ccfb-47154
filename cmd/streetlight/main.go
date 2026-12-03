// Command streetlight starts the configuration center: the HTTP server with
// the web inspector and device API, plus a fleet of simulated controllers
// that use the device-client library over real loopback HTTP and run the
// downloaded tables locally.
//
// Usage:
//
//	go run ./cmd/streetlight            # listens on 127.0.0.1:8080
//	ADDR=:9090 go run ./cmd/streetlight
package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"streetlight/internal/deviceclient"
	"streetlight/internal/domain"
	"streetlight/internal/simgen"
	"streetlight/internal/server"
)

func main() {
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	built := simgen.BuildDemo()
	eng := built.Engine

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()
	srv := &http.Server{Handler: server.New(eng).Handler()}
	go func() {
		log.Printf("配置中心服务已启动: http://%s （网页选灯溯源）", ln.Addr().String())
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http serve: %v", err)
		}
	}()

	ctx := context.Background()
	clients := make(map[string]*deviceclient.Client, len(built.AllLampIDs))
	controllers := make(map[string]*deviceclient.Controller, len(built.AllLampIDs))
	lastModel := make(map[string]string, len(built.AllLampIDs))

	// Initial bundle pull for every simulated controller (the device client
	// library talks to the server over loopback HTTP).
	for _, id := range built.AllLampIDs {
		cl := deviceclient.NewClient(baseURL, id)
		ctrl := deviceclient.NewController(cl)
		if _, err := ctrl.Sync(ctx, ""); err != nil {
			log.Printf("initial sync %s failed: %v", id, err)
		}
		clients[id] = cl
		controllers[id] = ctrl
		if l := eng.GetLamp(id); l != nil {
			lastModel[id] = l.ModelID
		}
	}
	log.Printf("模拟控制器车队已就绪：%d 盏灯（含 %d 盏传感器灯）", len(controllers), len(built.SensorLampIDs))

	sensorModel := simgen.NewSensorModel()

	// 1s simulation tick: controllers evaluate the cached table at real time.
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	go func() {
		for now := range tick.C {
			dateStr := now.Format("2006-01-02")
			minute := float64(now.Hour()*60 + now.Minute() + now.Second()/60)
			for id, ctrl := range controllers {
				lamp, ok := eng.LampSnapshot(id)
				if !ok {
					continue
				}
				ctrl.SetFault(lamp.Fault)
				if lamp.ModelID != lastModel[id] {
					ctrl.ResetMeter()
					lastModel[id] = lamp.ModelID
				}
				var lux *float64
				if lamp.HasSensor {
					sunsetMin := simgen.SunsetMinFor(lamp, dateStr)
					v := sensorModel.LuxAt(id, dateStr, sunsetMin, minute)
					lux = &v
				}
				ctrl.Tick(now, lux)
			}
		}
	}()

	// Periodic config sync (real devices poll; the client keeps the last
	// bundle on failure so local switching never stops).
	syncTicker := time.NewTicker(15 * time.Second)
	defer syncTicker.Stop()
	go func() {
		for range syncTicker.C {
			for id, ctrl := range controllers {
				if _, err := ctrl.Sync(ctx, ""); err != nil {
					log.Printf("sync %s: %v (继续使用本地缓存)", id, err)
				}
			}
		}
	}()

	// Periodic status + sensor reports to the server.
	reportTicker := time.NewTicker(60 * time.Second)
	defer reportTicker.Stop()
	go func() {
		for range reportTicker.C {
			now := time.Now()
			dateStr := now.Format("2006-01-02")
			for id, ctrl := range controllers {
				lamp, ok := eng.LampSnapshot(id)
				if !ok {
					continue
				}
				_ = clients[id].ReportStatus(ctx, ctrl.Status(now, nil))
				if lamp.HasSensor {
					sunsetMin := simgen.SunsetMinFor(lamp, dateStr)
					minute := float64(now.Hour()*60+now.Minute())
					v := sensorModel.LuxAt(id, dateStr, sunsetMin, minute)
					_ = clients[id].ReportSensor(ctx, []domain.LuxSample{{T: now, Lux: v}})
				}
			}
		}
	}()

	log.Printf("网页地址: http://%s/", ln.Addr().String())
	select {}
}
