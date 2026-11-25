package fuel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"sort"
	"time"
)

type ProtocolCurrentPhoto struct {
	ID    string
	Bytes []byte
}

// rollbackProtocolPhotos owns only the new uploads passed by this request.
// Keep the account pinned until it returns. Teardown survives credential expiry.
func (s *Service) rollbackProtocolPhotos(ctx context.Context, photos []ProtocolCurrentPhoto) error {
	if len(photos) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Admission publishes photo references with its durable user event.
	s.feed.mu.Lock()
	defer s.feed.mu.Unlock()
	events, err := s.local.db.LocalEvents(ctx, "feed")
	if err != nil {
		return err
	}
	retained := map[string]bool{}
	for _, raw := range events {
		var event FeedItem
		if err := json.Unmarshal(raw, &event); err != nil {
			return err
		}
		for _, id := range event.PhotoIDs {
			retained[id] = true
		}
	}
	p := s.photos
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, photo := range photos {
		m, ok := p.meta[photo.ID]
		if !ok || retained[photo.ID] {
			continue
		}
		// This tombstone rolls back an owned upload, not an account mutation.
		if err := appendJSONLine(p.idx, photoMeta{ID: photo.ID}); err != nil {
			return err
		}
		delete(p.meta, photo.ID)
		if err := os.Remove(filepath.Join(p.dir, filepath.Base(m.File))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

type ProtocolPhoto struct {
	ID               string   `json:"id"`
	AttachmentIndex  *int     `json:"attachment_index"`
	Role             string   `json:"role"`
	EntryID          string   `json:"entry_id"`
	CandidateItemIDs []string `json:"candidate_item_ids"`
	Availability     string   `json:"availability"`
}
type ProtocolPhotoSet struct {
	EntryID      string `json:"entry_id"`
	Availability string `json:"availability"`
	PhotoCount   int    `json:"photo_count"`
}
type ProtocolPhotos struct {
	ProtocolCollection[ProtocolPhoto]
	Sets ProtocolCollection[ProtocolPhotoSet] `json:"sets"`
}

// BuildProtocolPhotos attaches each stored set atomically in manifest order.
func BuildProtocolPhotos(ctx context.Context, r ProtocolPhotoReader, current []ProtocolCurrentPhoto, items []ProtocolItem, selectors ProtocolCollection[ProtocolSelector], text string) (ProtocolPhotos, [][]byte, error) {
	out := ProtocolPhotos{ProtocolCollection: protocolCollection([]ProtocolPhoto{}), Sets: protocolCollection([]ProtocolPhotoSet{})}
	images := [][]byte{}
	if len(current) > 4 {
		return out, nil, errors.New("protocol: more than four current photos")
	}
	seen := map[string]int{}
	total := 0
	for i, p := range current {
		if p.ID == "" {
			p.ID = fmt.Sprintf("current_%d", i)
		}
		if _, ok := seen[p.ID]; ok {
			return out, nil, errors.New("protocol: duplicate current photo ID")
		}
		raw, err := protocolModelJPEG(p.Bytes)
		if err != nil {
			return out, nil, err
		}
		index := len(images)
		images = append(images, raw)
		total += len(raw)
		out.Items = append(out.Items, ProtocolPhoto{ID: p.ID, AttachmentIndex: &index, Role: "current", CandidateItemIDs: []string{}, Availability: "available"})
		seen[p.ID] = index
	}
	byID := map[string]ProtocolItem{}
	for _, it := range items {
		byID[it.ItemID] = it
	}
	type candidate struct {
		entry    string
		at       time.Time
		priority int
	}
	selected := map[string]candidate{}
	for _, s := range selectors.Items {
		id, ok := s.AuthorizedItem()
		if !ok {
			continue
		}
		it, ok := byID[id]
		if !ok || (it.PhotoEntryID == "" && len(it.PhotoIDs) == 0) {
			continue
		}
		priority := 0
		if s.Rule == "newest_entry" {
			priority = 1
		}
		old, exists := selected[it.PhotoEntryID]
		if !exists || priority < old.priority {
			selected[it.PhotoEntryID] = candidate{it.PhotoEntryID, it.CreatedAt, priority}
		}
	}
	if protocolDeictic(text) {
		newest := time.Time{}
		for _, it := range items {
			if it.Kind == "food" && it.EntryID != "" && it.CreatedAt.After(newest) {
				newest = it.CreatedAt
			}
		}
		for _, it := range items {
			if it.Kind == "food" && it.PhotoEntryID != "" && it.CreatedAt.Equal(newest) {
				if _, ok := selected[it.PhotoEntryID]; !ok {
					selected[it.PhotoEntryID] = candidate{it.PhotoEntryID, it.CreatedAt, 1}
				}
			}
		}
	}
	ordered := []candidate{}
	for _, c := range selected {
		ordered = append(ordered, c)
	}
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.priority != b.priority {
			return a.priority < b.priority
		}
		if !a.at.Equal(b.at) {
			return a.at.After(b.at)
		}
		return a.entry < b.entry
	})
	if len(ordered) > 2 {
		out.Complete = false
		out.Sets.Complete = false
		out.Sets.OmittedCount = len(ordered) - 2
		ordered = ordered[:2]
	}
	refs := 0
	for _, chosen := range ordered {
		entry := chosen.entry
		ids := []string{}
		status := "available"
		if r == nil {
			status = "unavailable"
		} else {
			var err error
			ids, err = r.ProtocolPhotoSet(ctx, entry)
			if err != nil {
				status = "unavailable"
			}
		}
		unique := []string{}
		for _, id := range ids {
			if !protocolContains(unique, id) {
				unique = append(unique, id)
			}
		}
		ids = unique
		if len(ids) == 0 && status == "available" {
			status = "missing"
		}
		needed := 0
		for _, id := range ids {
			if _, ok := seen[id]; !ok {
				needed++
			}
		}
		for _, id := range ids {
			if index, ok := seen[id]; ok && out.Items[index].Role == "current" {
				status = "current_overlap"
			}
		}
		if refs+needed > 4 {
			status = "capacity"
		}
		rawSet := map[string][]byte{}
		size := 0
		if status == "available" {
			for _, id := range ids {
				if _, ok := seen[id]; ok {
					continue
				}
				raw, err := r.ProtocolPhoto(ctx, id)
				if err != nil || len(raw) == 0 {
					status = "missing"
					break
				}
				raw, err = protocolModelJPEG(raw)
				if err != nil {
					status = "unavailable"
					break
				}
				rawSet[id] = raw
				size += len(raw)
			}
			if total+size > 16*1024*1024 {
				status = "capacity"
			}
		}
		out.Sets.Items = append(out.Sets.Items, ProtocolPhotoSet{EntryID: entry, Availability: status, PhotoCount: len(ids)})
		if status != "available" {
			out.Complete = false
			out.OmittedCount += needed
			out.Sets.Complete = false
			continue
		}
		candidateIDs := []string{}
		for _, it := range items {
			if it.PhotoEntryID == entry {
				candidateIDs = append(candidateIDs, it.ItemID)
			}
		}
		sort.Strings(candidateIDs)
		for _, id := range ids {
			if index, ok := seen[id]; ok {
				// A shared image is attached once and retains all candidate identities.
				for _, candidateID := range candidateIDs {
					if !protocolContains(out.Items[index].CandidateItemIDs, candidateID) {
						out.Items[index].CandidateItemIDs = append(out.Items[index].CandidateItemIDs, candidateID)
					}
				}
				continue
			}
			index := len(images)
			raw := rawSet[id]
			images = append(images, raw)
			total += len(raw)
			refs++
			out.Items = append(out.Items, ProtocolPhoto{ID: id, AttachmentIndex: &index, Role: "reference", EntryID: entry, CandidateItemIDs: append([]string{}, candidateIDs...), Availability: "available"})
			seen[id] = index
		}
	}
	if total > 16*1024*1024 {
		return out, nil, errors.New("protocol: model attachments exceed 16 MiB")
	}
	return out, images, protocolSize(out, 4*1024, "photos")
}

func protocolModelJPEG(raw []byte) ([]byte, error) {
	if len(raw) == 0 || len(raw) > 8*1024*1024 {
		return nil, errors.New("protocol: image is empty or exceeds 8 MiB")
	}
	kind, ok := sniffImage(raw)
	if !ok {
		return nil, errors.New("protocol: unsupported image")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("protocol: invalid image: %w", err)
	}
	// Bound decoded memory before invoking an image decoder.
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxMegapixels {
		return nil, errors.New("protocol: image dimensions exceed processing limit")
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	if kind == "jpeg" {
		img = applyOrientation(img, jpegOrientation(raw))
	}
	var b bytes.Buffer
	if err = jpeg.Encode(&b, scaleToLongEdge(img, modelLongEdge), &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	if b.Len() > 2*1024*1024 {
		return nil, errors.New("protocol: processed image exceeds 2 MiB")
	}
	return b.Bytes(), nil
}
func (r *ProtocolServiceReader) ProtocolPhotoSet(ctx context.Context, entry string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e, ok := r.Service.journal.Entry(entry)
	if !ok {
		return nil, errors.New("protocol: unknown photo owner")
	}
	return append([]string{}, e.PhotoIDs...), nil
}
func (r *ProtocolServiceReader) ProtocolPhoto(ctx context.Context, id string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := r.Service.photos
	p.mu.Lock()
	meta, ok := p.meta[id]
	p.mu.Unlock()
	if !ok || p.now().Sub(meta.At) > 30*24*time.Hour {
		return nil, errors.New("protocol: photo missing or expired")
	}
	path := p.path(id)
	if path == "" {
		return nil, errors.New("protocol: photo missing")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > 8*1024*1024 {
		return nil, errors.New("protocol: stored photo exceeds processing limit")
	}
	// Existing store metadata resolves the path. No caller path reaches the file read.
	return os.ReadFile(path)
}

// protocolPhotoOwner follows retained photo IDs to their original complete set.
func (r *ProtocolServiceReader) protocolPhotoOwner(ids []string) string {
	var owner Entry
	for _, e := range r.Service.journal.Entries() {
		matches := len(ids) > 0
		for _, id := range ids {
			matches = matches && protocolContains(e.PhotoIDs, id)
		}
		if matches && (owner.ID == "" || e.CreatedAt.Before(owner.CreatedAt) || (e.CreatedAt.Equal(owner.CreatedAt) && e.ID < owner.ID)) {
			owner = e
		}
	}
	return owner.ID
}
