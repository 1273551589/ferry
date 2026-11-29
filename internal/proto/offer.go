package proto

import "github.com/sleep/ferry/internal/errs"

// SplitOffer splits on item boundaries, measuring the actual compact encoding.
// The 1 MiB threshold applies to payload, excluding the five-byte frame header.
func SplitOffer(p Offer) ([]Frame, error) {
	if uint64(p.TotalFiles) != uint64(len(p.Items)) || p.Compress != 0 {
		return nil, errs.ErrFrame
	}
	const header = 37 // session + totals + chunk_size + compress + item count
	parts := []Frame{}
	start, size := 0, header
	for i, v := range p.Items {
		w := new(Writer)
		writeItem(w, v)
		if w.Err() != nil {
			return nil, w.Err()
		}
		if size+len(w.buf) > OfferFragmentSize {
			part := p
			part.Items = p.Items[start:i]
			if start != 0 {
				part.TotalFiles = 0
			}
			parts = append(parts, Frame{OfferType, part})
			start = i
			size = header
		}
		size += len(w.buf)
	}
	part := p
	part.Items = p.Items[start:]
	if start != 0 {
		part.TotalFiles = 0
	}
	parts = append(parts, Frame{OfferType, part})
	return parts, nil
}

// JoinOffers verifies fragment metadata and declared item count before joining.
// The caller collects frames in stream order; no network/session state is kept.
func JoinOffers(parts []Frame) (Offer, error) {
	if len(parts) == 0 {
		return Offer{}, errs.ErrFrame
	}
	first, ok := parts[0].Payload.(Offer)
	if !ok || parts[0].Type != OfferType {
		return Offer{}, errs.ErrFrame
	}
	var count uint64
	for i, f := range parts {
		p, ok := f.Payload.(Offer)
		if !ok || f.Type != OfferType || p.SessionID != first.SessionID || p.TotalBytes != first.TotalBytes || p.ChunkSize != first.ChunkSize || p.Compress != 0 || i > 0 && p.TotalFiles != 0 {
			return Offer{}, errs.ErrFrame
		}
		b, err := f.MarshalBinary()
		if err != nil || len(b)-5 > OfferFragmentSize {
			return Offer{}, errs.ErrFrame
		}
		count += uint64(len(p.Items))
		if count > uint64(first.TotalFiles) {
			return Offer{}, errs.ErrFrame
		}
	}
	if count != uint64(first.TotalFiles) {
		return Offer{}, errs.ErrFrame
	}
	first.Items = make([]FileItem, 0, int(count))
	for _, f := range parts {
		first.Items = append(first.Items, f.Payload.(Offer).Items...)
	}
	return first, nil
}

// MarshalBinary is also the bitmap BLOB encoding specified in §9.1, with
// Base/WordCount prefixed for wire use. SQLite may store the words separately.
func (p Bitmap) MarshalBinary() ([]byte, error) {
	w := new(Writer)
	writeBitmap(w, p)
	if w.Err() != nil {
		return nil, w.Err()
	}
	return w.Bytes(), nil
}
func (p *Bitmap) UnmarshalBinary(b []byte) error {
	if p == nil || len(b) > MaxPayload {
		return errs.ErrFrame
	}
	r := NewReader(b)
	v := readBitmap(r)
	if err := r.finish(); err != nil {
		return err
	}
	*p = v
	return nil
}
