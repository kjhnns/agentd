package fuel

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"
	"time"
)

func protocolJPEG(t *testing.T, c color.RGBA, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func TestProtocolPhotos(t *testing.T) {
	red := protocolJPEG(t, color.RGBA{R: 255, A: 255}, 4, 4)
	blue := protocolJPEG(t, color.RGBA{B: 255, A: 255}, 4, 4)
	for _, tc := range []struct {
		name          string
		first, second []string
		missing       string
		current       int
		want          int
		status        string
	}{
		{"current plus set", []string{"a", "b"}, nil, "", 2, 4, "available"},
		{"shared IDs", []string{"a", "a", "b"}, []string{"b", "c"}, "", 0, 3, "available"},
		{"whole oversized set", []string{"a", "b", "c", "d", "e"}, nil, "", 1, 1, "capacity"},
		{"no partial missing", []string{"a", "b"}, nil, "b", 1, 1, "missing"},
		{"second cannot fit", []string{"a", "b", "c"}, []string{"d", "e"}, "", 0, 3, "capacity"},
		{"empty set", nil, nil, "", 0, 0, "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, req := protocolFixture()
			a := protocolTestItem("a", "rice", "2026-11-25", req.Turn.EffectiveAt)
			b := protocolTestItem("b", "soup", "2026-11-25", req.Turn.EffectiveAt.Add(-time.Second))
			f.sets[a.EntryID] = tc.first
			f.sets[b.EntryID] = tc.second
			for _, id := range []string{"a", "b", "c", "d", "e"} {
				f.images[id] = blue
			}
			delete(f.images, tc.missing)
			sels := protocolCollection([]ProtocolSelector{{Complete: true, CandidateItemIDs: []string{"a"}}})
			if tc.second != nil {
				sels.Items = append(sels.Items, ProtocolSelector{Complete: true, CandidateItemIDs: []string{"b"}})
			}
			current := []ProtocolCurrentPhoto{}
			for i := 0; i < tc.current; i++ {
				current = append(current, ProtocolCurrentPhoto{ID: string(rune('x' + i)), Bytes: red})
			}
			manifest, images, err := BuildProtocolPhotos(context.Background(), f, current, []ProtocolItem{a, b}, sels, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(images) != tc.want || len(manifest.Items) != tc.want {
				t.Fatalf("images=%d manifest=%+v", len(images), manifest)
			}
			if got := manifest.Sets.Items[len(manifest.Sets.Items)-1].Availability; got != tc.status {
				t.Fatalf("status=%s", got)
			}
			for i, p := range manifest.Items {
				if p.AttachmentIndex == nil || *p.AttachmentIndex != i {
					t.Fatal("manifest order")
				}
				img, err := jpeg.Decode(bytes.NewReader(images[i]))
				if err != nil {
					t.Fatal(err)
				}
				r, _, b, _ := img.At(0, 0).RGBA()
				if i < tc.current {
					if p.Role != "current" || r < b {
						t.Fatal("current order")
					}
				} else if p.Role != "reference" || b < r {
					t.Fatal("reference order")
				}
			}
		})
	}
}
func TestProtocolPhotoSelection(t *testing.T) {
	f, req := protocolFixture()
	raw := protocolJPEG(t, color.RGBA{G: 255, A: 255}, 4, 4)
	items := []ProtocolItem{}
	for i, id := range []string{"a", "b", "c"} {
		it := protocolTestItem(id, "rice", "2026-11-25", req.Turn.EffectiveAt.Add(time.Duration(i)*time.Minute))
		items = append(items, it)
		f.sets[it.EntryID] = []string{id}
		f.images[id] = raw
	}
	for _, tc := range []struct {
		name, text string
		selectors  []ProtocolSelector
		want       string
		omitted    int
	}{
		{"explicit before newest", "that", []ProtocolSelector{{Complete: true, CandidateItemIDs: []string{"a"}}}, "entry_a,entry_c", 0},
		{"ties attach newest context", "", []ProtocolSelector{{Complete: true, CandidateItemIDs: []string{"a", "b"}}}, "entry_c", 0},
		{"incomplete attaches newest context", "", []ProtocolSelector{{Complete: false, CandidateItemIDs: []string{"a"}}}, "entry_c", 0},
		{"two entries only", "", []ProtocolSelector{{Complete: true, CandidateItemIDs: []string{"a"}}, {Complete: true, CandidateItemIDs: []string{"b"}}, {Complete: true, CandidateItemIDs: []string{"c"}}}, "entry_c,entry_b", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, err := BuildProtocolPhotos(context.Background(), f, nil, items, protocolCollection(tc.selectors), tc.text)
			if err != nil {
				t.Fatal(err)
			}
			ids := []string{}
			for _, s := range m.Sets.Items {
				ids = append(ids, s.EntryID)
			}
			if strings.Join(ids, ",") != tc.want || m.Sets.OmittedCount != tc.omitted {
				t.Fatal(m)
			}
		})
	}
}
func TestProtocolPhotoLimits(t *testing.T) {
	raw := protocolJPEG(t, color.RGBA{A: 255}, 4, 4)
	for _, tc := range []struct {
		name string
		n    int
		data []byte
		id   string
		bad  bool
	}{{"four", 4, raw, "", false}, {"five", 5, raw, "", true}, {"bad image", 1, []byte("bad"), "", true}, {"empty image", 1, nil, "", true}, {"upload bytes", 1, make([]byte, 8*1024*1024+1), "", true}, {"metadata bytes", 1, raw, strings.Repeat("x", 4096), true}, {"duplicate current IDs", 2, raw, "same", true}} {
		t.Run(tc.name, func(t *testing.T) {
			current := []ProtocolCurrentPhoto{}
			for i := 0; i < tc.n; i++ {
				current = append(current, ProtocolCurrentPhoto{ID: tc.id, Bytes: tc.data})
			}
			_, _, err := BuildProtocolPhotos(context.Background(), nil, current, nil, protocolCollection([]ProtocolSelector{}), "")
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
		})
	}
	for _, size := range [][2]int{{2000, 1000}, {1000, 2000}, {16, 16}} {
		t.Run("scale", func(t *testing.T) {
			raw := protocolJPEG(t, color.RGBA{A: 255}, size[0], size[1])
			got, err := protocolModelJPEG(raw)
			if err != nil {
				t.Fatal(err)
			}
			cfg, _, err := image.DecodeConfig(bytes.NewReader(got))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Width > 1568 || cfg.Height > 1568 || len(got) > 2*1024*1024 {
				t.Fatal(cfg)
			}
		})
	}
}
func TestProtocolStoredPhotoReader(t *testing.T) {
	h := newHarnessMode(t, true)
	h.svc.Stop()
	raw := protocolJPEG(t, color.RGBA{R: 255, A: 255}, 4, 4)
	id, err := h.svc.photos.save(raw)
	if err != nil {
		t.Fatal(err)
	}
	r := &ProtocolServiceReader{Service: h.svc}
	for _, tc := range []struct {
		name, id string
		expire   bool
		bad      bool
	}{{"own", id, false, false}, {"foreign", "ph_other", false, true}, {"path", "../../etc/passwd", false, true}, {"expired", id, true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.expire {
				h.svc.photos.mu.Lock()
				m := h.svc.photos.meta[id]
				m.At = m.At.Add(-31 * 24 * time.Hour)
				h.svc.photos.meta[id] = m
				h.svc.photos.mu.Unlock()
			}
			got, err := r.ProtocolPhoto(context.Background(), tc.id)
			if (err != nil) != tc.bad {
				t.Fatal(err)
			}
			if !tc.bad && !bytes.Equal(got, raw) {
				t.Fatal("different photo")
			}
		})
	}
}

func TestProtocolImageDimensionAndAttachmentBounds(t *testing.T) {
	raw := protocolJPEG(t, color.RGBA{A: 255}, 4, 4)
	oversized := append([]byte{}, raw...)
	for i := 0; i+9 < len(oversized); i++ {
		if oversized[i] == 0xff && oversized[i+1] == 0xc0 {
			oversized[i+5], oversized[i+6] = 0x17, 0x70
			oversized[i+7], oversized[i+8] = 0x17, 0x70
			break
		}
	}
	if _, err := protocolModelJPEG(oversized); err == nil {
		t.Fatal("oversized dimensions accepted")
	}
	f, req := protocolFixture()
	it := protocolTestItem("a", "rice", "2026-11-25", req.Turn.EffectiveAt)
	f.sets[it.EntryID] = []string{"a", "b", "c", "d"}
	for _, id := range f.sets[it.EntryID] {
		f.images[id] = raw
	}
	current := []ProtocolCurrentPhoto{}
	for i := 0; i < 4; i++ {
		current = append(current, ProtocolCurrentPhoto{Bytes: raw})
	}
	m, images, err := BuildProtocolPhotos(context.Background(), f, current, []ProtocolItem{it}, protocolCollection([]ProtocolSelector{{Complete: true, CandidateItemIDs: []string{"a"}}}), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Items) != 8 || len(images) != 8 {
		t.Fatal("lost a view")
	}
	size := 0
	for _, b := range images {
		size += len(b)
		if len(b) > 2<<20 {
			t.Fatal("individual byte cap")
		}
	}
	if size > 16<<20 {
		t.Fatal("total byte cap")
	}
}

func TestProtocolMovedPhotoProvenance(t *testing.T) {
	for _, withPhoto := range []bool{false, true} {
		t.Run(fmt.Sprint(withPhoto), func(t *testing.T) {
			h := newHarnessMode(t, true, func(o *Options) { o.StoreMode = "local"; o.Chat.OpToken = opTok })
			h.svc.Stop()
			red := protocolJPEG(t, color.RGBA{R: 255, A: 255}, 4, 4)
			blue := protocolJPEG(t, color.RGBA{B: 255, A: 255}, 4, 4)
			p1, err := h.svc.photos.save(red)
			if err != nil {
				t.Fatal(err)
			}
			open := func(photos []string) (*chatTurn, Entry) {
				e := Entry{ID: newID("en_"), Date: h.svc.today(), EatenAt: h.clk.Now(), CreatedAt: h.clk.Now(), Intent: "log", Chat: chatAgent, Agent: agentPending, PhotoIDs: photos}
				if err := h.svc.journal.Append(journalRec{T: "txn", Entry: &e}); err != nil {
					t.Fatal(err)
				}
				return h.svc.turnOpen(e, h.clk.Now()), e
			}
			first, original := open([]string{p1})
			localCheck(t, h.op("POST", "/fuel/items", first.cap, map[string]any{"client_id": "photo-rice-0001", "items": []any{food("rice", 100, 130, 3, 0.1)}}))
			h.svc.turnClose(first)
			original, _ = h.svc.journal.Entry(original.ID)
			h.clk.Add(time.Minute)
			var photos []string
			if withPhoto {
				p2, err := h.svc.photos.save(blue)
				if err != nil {
					t.Fatal(err)
				}
				photos = []string{p2}
			}
			second, mutation := open(photos)
			if withPhoto {
				localCheck(t, h.op("POST", "/fuel/items", second.cap, map[string]any{"client_id": "photo-toast-0001", "items": []any{food("toast", 40, 100, 3, 0.2)}}))
			}
			localCheck(t, h.op("POST", "/fuel/move", second.cap, map[string]any{"client_id": "photo-move-0001", "day": "yesterday", "items": original.ItemIDs}))
			h.svc.turnClose(second)
			r := &ProtocolServiceReader{Service: h.svc}
			day, err := r.ProtocolDay(context.Background(), dateAdd(h.svc.today(), -1))
			if err != nil || len(day.Items) != 1 {
				t.Fatalf("day %+v: %v", day, err)
			}
			item := day.Items[0]
			if item.EntryID != mutation.ID || item.PhotoEntryID != original.ID || strings.Join(item.PhotoIDs, ",") != p1 {
				t.Fatalf("provenance %+v", item)
			}
			sels := protocolCollection([]ProtocolSelector{{Complete: true, CandidateItemIDs: []string{item.ItemID}}})
			manifest, images, err := BuildProtocolPhotos(context.Background(), r, nil, day.Items, sels, "correct rice")
			if err != nil || len(images) != 1 || !manifest.Complete {
				t.Fatalf("manifest %+v: %v", manifest, err)
			}
			if manifest.Items[0].ID != p1 || manifest.Items[0].EntryID != original.ID || strings.Join(manifest.Items[0].CandidateItemIDs, ",") != item.ItemID {
				t.Fatal(manifest)
			}
			want, _ := protocolModelJPEG(red)
			if !bytes.Equal(images[0], want) {
				t.Fatal("attached another meal's photo")
			}
		})
	}
}

func TestProtocolMissingPhotoProvenance(t *testing.T) {
	for _, retained := range []bool{false, true} {
		t.Run(fmt.Sprint(retained), func(t *testing.T) {
			f, req := protocolFixture()
			older := protocolTestItem("old", "rice", "2026-11-25", req.Turn.EffectiveAt.Add(-time.Hour))
			newest := protocolTestItem("new", "toast", "2026-11-25", req.Turn.EffectiveAt)
			newest.PhotoEntryID = ""
			if retained {
				newest.PhotoIDs = []string{"missing-owner-photo"}
				f.fail = ""
			}
			f.sets[older.PhotoEntryID] = []string{"old-photo"}
			f.images["old-photo"] = protocolJPEG(t, color.RGBA{R: 255, A: 255}, 4, 4)
			selectors := protocolCollection([]ProtocolSelector{{Complete: true, CandidateItemIDs: []string{newest.ItemID}}})
			manifest, images, err := BuildProtocolPhotos(context.Background(), f, nil, []ProtocolItem{older, newest}, selectors, "that")
			if err != nil {
				t.Fatal(err)
			}
			if len(images) != 0 {
				t.Fatal("used an older meal's photos")
			}
			if retained && (manifest.Complete || len(manifest.Sets.Items) != 1) {
				t.Fatal("missing provenance was not reported")
			}
		})
	}
}
