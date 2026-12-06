// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"runtime"
	"sync"
	"testing"
	"time"
)

// legacySessionMu stands in for the Session.mu that the pre-P5 accessor took.
// The session itself no longer has a mutex (P1 made its fields single-writer +
// atomic-read), but the frozen "before" implementation needs the same lock
// acquisition to stay comparable.
var legacySessionMu sync.RWMutex

// legacyGetACLIdentity is the pre-P5 accessor: it copies the identity and the
// password slice under the session lock. It is the "before" side of the ACL
// identity benchmark.
func legacyGetACLIdentity(s *Session) *SessionACLIdentity {
	legacySessionMu.RLock()
	defer legacySessionMu.RUnlock()
	cur := s.aclIdentity
	if cur == nil {
		return nil
	}
	return &SessionACLIdentity{
		Username:       cur.Username,
		CredentialHash: cur.CredentialHash,
		Password:       append([]byte(nil), cur.Password...),
		Revision:       cur.Revision,
		ForcedDB:       cur.ForcedDB,
	}
}

func benchmarkQPSAllow(b *testing.B, limit int64, allow func(time.Time) bool) {
	step := time.Second / time.Duration(limit) * 2
	now := time.Unix(1000, 0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now = now.Add(step)
		if !allow(now) {
			b.Fatalf("step %d was rejected", i)
		}
	}
}

func benchmarkQPSAllowParallel(b *testing.B, limit int64, allow func(time.Time) bool) {
	goroutines := int64(runtime.GOMAXPROCS(0))
	if goroutines < 1 {
		goroutines = 1
	}
	step := time.Duration(2*goroutines) * time.Second / time.Duration(limit)
	if step <= 0 {
		step = time.Nanosecond
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		now := time.Unix(1000, 0)
		for pb.Next() {
			now = now.Add(step)
			allow(now)
		}
	})
}

func BenchmarkQPSLimiterAllow(b *testing.B) {
	for _, tc := range []struct {
		name  string
		limit int64
	}{
		{"small-limit-64", 64},
		{"high-limit-1M", 1 << 20},
	} {
		b.Run("p5/"+tc.name, func(b *testing.B) {
			limiter := newTestQPSLimiter(b, tc.limit, time.Unix(1000, 0))
			benchmarkQPSAllow(b, tc.limit, limiter.Allow)
		})
		b.Run("legacy/"+tc.name, func(b *testing.B) {
			limiter := newLegacyQPSLimiter(tc.limit, time.Unix(1000, 0))
			benchmarkQPSAllow(b, tc.limit, limiter.Allow)
		})
	}
}

func BenchmarkQPSLimiterAllowParallel(b *testing.B) {
	for _, tc := range []struct {
		name  string
		limit int64
	}{
		{"small-limit-64", 64},
		{"high-limit-1M", 1 << 20},
	} {
		b.Run("p5/"+tc.name, func(b *testing.B) {
			limiter := newTestQPSLimiter(b, tc.limit, time.Unix(1000, 0))
			benchmarkQPSAllowParallel(b, tc.limit, limiter.Allow)
		})
		b.Run("legacy/"+tc.name, func(b *testing.B) {
			limiter := newLegacyQPSLimiter(tc.limit, time.Unix(1000, 0))
			benchmarkQPSAllowParallel(b, tc.limit, limiter.Allow)
		})
	}
}

func BenchmarkACLIdentityLookup(b *testing.B) {
	session := &Session{}
	session.setACLIdentity(aclTestIdentity(1))

	b.Run("p5-atomic-load", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if session.getACLIdentity() == nil {
				b.Fatal("identity disappeared")
			}
		}
	})
	b.Run("legacy-copy-under-rlock", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if legacyGetACLIdentity(session) == nil {
				b.Fatal("identity disappeared")
			}
		}
	})
}

func BenchmarkMirrorCommandLookup(b *testing.B) {
	sink := newMirrorSink(nil)
	legacy := newLegacyMirrorOps()
	known := mirrorTestRequest("SET", FlagWrite, 0, "k", "v")
	unknown := mirrorTestRequest("XOPERATOR", FlagMayWrite, 0, "k")

	b.Run("p5-known", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			info, denied := mirrorDenied(known.OpStr, known.OpFlag)
			if denied {
				b.Fatalf("%s denied", known.OpStr)
			}
			sink.recordOp(known.OpStr, info)
		}
	})
	b.Run("p5-deny-decision-only", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, denied := mirrorDenied(known.OpStr, known.OpFlag); denied {
				b.Fatalf("%s denied", known.OpStr)
			}
		}
	})
	b.Run("legacy-known", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if legacyMirrorDenied(known.OpStr) {
				b.Fatalf("%s denied", known.OpStr)
			}
			legacy.recordOp(known.OpStr)
		}
	})
	b.Run("legacy-deny-decision-only", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if legacyMirrorDenied(known.OpStr) {
				b.Fatalf("%s denied", known.OpStr)
			}
		}
	})
	b.Run("p5-unknown", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			info, denied := mirrorDenied(unknown.OpStr, unknown.OpFlag)
			if denied {
				b.Fatalf("%s denied", unknown.OpStr)
			}
			sink.recordOp(unknown.OpStr, info)
		}
	})
	b.Run("legacy-unknown", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if legacyMirrorDenied(unknown.OpStr) {
				b.Fatalf("%s denied", unknown.OpStr)
			}
			legacy.recordOp(unknown.OpStr)
		}
	})
}
