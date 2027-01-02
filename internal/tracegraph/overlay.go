package tracegraph

import "errors"

// ValidateCitationOverlay checks the bounded local scope before network access.
func ValidateCitationOverlay(m Manifest, members []string, max int) error {
	if len(m.Records) == 0 || len(m.Links)+len(m.DeleteLinks)+len(m.DeleteRecords) != 0 {
		return errors.New("citation overlay requires records only; graph links and deletions are forbidden")
	}
	if err := m.Validate(members, max); err != nil {
		return err
	}
	for _, rec := range m.Records {
		if rec.SourceRevision == "" {
			return errors.New("citation overlay requires nonempty source_revision")
		}
	}
	return nil
}

// ApplyCitationOverlay changes navigation only, after validating every selected
// identity against the current documents returned by Layer. It is atomic on error.
// The caller explicitly trusts the local refresh output; this is not verification
// of the selected reviewer's claims.
func (r *Result) ApplyCitationOverlay(m Manifest, members []string, max int, origins Origins) error {
	if err := origins.Validate(); err != nil {
		return err
	}
	if err := ValidateCitationOverlay(m, members, max); err != nil {
		return err
	}
	indices := map[ID]int{}
	for i, d := range r.Documents {
		id := d.Reference.Identity()
		if _, duplicate := indices[id]; duplicate || d.Record.Identity() != id {
			return errors.New("citation overlay requires distinct matching returned document identities")
		}
		indices[id] = i
	}
	updated := append([]Document(nil), r.Documents...)
	for _, rec := range m.Records {
		i, ok := indices[rec.Identity()]
		if !ok {
			return errors.New("citation overlay identity is missing from returned documents; narrow overlay scope")
		}
		d := &updated[i]
		old := d.Record
		if rec.SourceRevision == "" || old.SourceRevision == "" || rec.SourceRevision != old.SourceRevision {
			return errors.New("citation overlay source_revision mismatch or missing; reviewer proof unavailable")
		}
		if rec.Kind != old.Kind || rec.SourceNamespace != old.SourceNamespace || rec.RunID != old.RunID || rec.BoardID != old.BoardID {
			return errors.New("citation overlay cannot replace kind, source namespace, run or board identity")
		}
		if rec.Kind != "evidence" && (rec.SessionID != old.SessionID || rec.TraceID != old.TraceID) {
			return errors.New("citation overlay cannot replace original session or trace identity")
		}
		if len(rec.Attempts) < len(old.Attempts) {
			return errors.New("citation overlay cannot remove original attempts")
		}
		for j, a := range old.Attempts {
			if rec.Attempts[j] != a {
				return errors.New("citation overlay cannot replace original attempt provenance")
			}
		}
		d.SourceLinks = rec.sourceLinks(origins)
		d.NavigationNotice = "Revision-matched local navigation only; not independent proof. Graph metadata and citations remain historical."
		if rec.Kind == "evidence" {
			d.SourceLinks[0].Label = "Reviewer citation (revision matched; navigation only)"
			d.SourceLinks = append(d.SourceLinks, old.sourceLinks(origins)...)
		}
	}
	r.Documents = updated
	return nil
}
