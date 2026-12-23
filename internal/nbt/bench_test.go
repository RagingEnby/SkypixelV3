package nbt

import "testing"

// The benchmarks decode payloads from testdata/golden.json. Python times for
// the same payloads are in the domain slice notes.
func benchmarkGolden(b *testing.B, name string) {
	payload := loadGolden(b)[name].B64
	if payload == "" {
		b.Fatalf("no golden case %q", name)
	}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := DecodeSingle(payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeHelmet(b *testing.B)    { benchmarkGolden(b, "realistic_helmet") }
func BenchmarkDecodePet(b *testing.B)       { benchmarkGolden(b, "realistic_pet") }
func BenchmarkDecodeBackpack(b *testing.B)  { benchmarkGolden(b, "realistic_backpack") }
func BenchmarkDecodeInventory(b *testing.B) { benchmarkGolden(b, "realistic_inventory") }

func BenchmarkDecodeHelmetParallel(b *testing.B) {
	payload := loadGolden(b)["realistic_helmet"].B64
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := DecodeSingle(payload); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
