//go:build cef && !windows

package cefhost

import "testing"

func TestChildLaunchCircuitBreaker(t *testing.T) {
	t.Run("normal startup burst does not trip", func(t *testing.T) {
		resetChildLaunchTrackerForTest()
		startup := [][2]string{
			{"gpu-process", ""},
			{"utility", "network.mojom.NetworkService"},
			{"utility", "storage.mojom.StorageService"},
			{"utility", "mac_notifications.mojom.MacNotificationProvider"},
			{"renderer", ""},
			{"renderer", ""},
		}
		for i, pair := range startup {
			tripped, reason, _ := evalChildLaunchForTest(1000+int64(i*50), pair[0], pair[1], true)
			if tripped {
				t.Fatalf("normal startup launch %d (%v) tripped breaker: %s", i, pair, reason)
			}
		}
	})

	t.Run("missing helper executable trips on third launch", func(t *testing.T) {
		resetChildLaunchTrackerForTest()
		for i := 1; i <= 2; i++ {
			tripped, reason, _ := evalChildLaunchForTest(5000+int64(i*5), "utility", "audio.mojom.AudioService", false)
			if tripped {
				t.Fatalf("missing helper tripped too early on launch %d: %s", i, reason)
			}
		}
		tripped, reason, cnt := evalChildLaunchForTest(5020, "utility", "audio.mojom.AudioService", false)
		if !tripped || reason != "missing-helper" || cnt != 3 {
			t.Fatalf("got tripped=%v reason=%q count=%d, want true missing-helper 3", tripped, reason, cnt)
		}
	})

	t.Run("looping utility service with existing binary trips at 8", func(t *testing.T) {
		resetChildLaunchTrackerForTest()
		for i := 1; i <= 7; i++ {
			tripped, reason, _ := evalChildLaunchForTest(10000+int64(i*100), "utility", "audio.mojom.AudioService", true)
			if tripped {
				t.Fatalf("tripped too early on launch %d: %s", i, reason)
			}
		}
		tripped, reason, cnt := evalChildLaunchForTest(10800, "utility", "audio.mojom.AudioService", true)
		if !tripped || reason != "service-loop" || cnt != 8 {
			t.Fatalf("got tripped=%v reason=%q count=%d, want true service-loop 8", tripped, reason, cnt)
		}
	})

	t.Run("sliding window expires older launches", func(t *testing.T) {
		resetChildLaunchTrackerForTest()
		for i := 0; i < 6; i++ {
			tripped, _, _ := evalChildLaunchForTest(1000+int64(i*100), "utility", "audio.mojom.AudioService", true)
			if tripped {
				t.Fatalf("unexpected trip during first burst at %d", i)
			}
		}
		// Advance beyond 5000ms window: another 6 launches must not trip.
		for i := 0; i < 6; i++ {
			tripped, reason, _ := evalChildLaunchForTest(8000+int64(i*100), "utility", "audio.mojom.AudioService", true)
			if tripped {
				t.Fatalf("expired launches falsely tripped breaker at %d: %s", i, reason)
			}
		}
	})

	t.Run("global rate limit trips at 25 launches in 5s", func(t *testing.T) {
		resetChildLaunchTrackerForTest()
		services := []string{"svc.A", "svc.B", "svc.C", "svc.D", "svc.E"}
		for i := 1; i <= 24; i++ {
			tripped, reason, _ := evalChildLaunchForTest(20000+int64(i*10), "utility", services[i%len(services)], true)
			if tripped {
				t.Fatalf("tripped too early at %d: %s", i, reason)
			}
		}
		tripped, reason, cnt := evalChildLaunchForTest(20300, "utility", "svc.Z", true)
		if !tripped || reason != "global-rate-limit" || cnt != 25 {
			t.Fatalf("got tripped=%v reason=%q count=%d, want true global-rate-limit 25", tripped, reason, cnt)
		}
	})
}
