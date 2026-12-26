// Parking: while a finished pack is being screened or held, its torrent is moved to the review category, which no arr
// app watches, so Sonarr cannot import it by itself. It is moved back when the check passes, and set aside (never
// deleted) when the pack is rejected or the job deleted.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jordanfelle/consolidarr/internal/qbit"
	"github.com/jordanfelle/consolidarr/internal/sonarr"
	"github.com/jordanfelle/consolidarr/internal/store"
)

// screenUnparkWait is how long Sonarr gets to list a returned download again before the usual rules judge its absence.
const screenUnparkWait = 15 * time.Minute

type screenParking struct {
	From    string `json:"from"`    // the category it came from
	Content string `json:"content"` // where its files were then
}

func screenParkKey(id int64) string   { return fmt.Sprintf("screenpark:%d", id) }
func screenUnparkKey(id int64) string { return fmt.Sprintf("screenunpark:%d", id) }

func (e *Engine) parking(id int64) *screenParking {
	var p screenParking
	if json.Unmarshal([]byte(e.St.KV(screenParkKey(id))), &p) != nil {
		return nil
	}
	return &p
}

func reviewCategory(set store.Settings) string {
	if set.ReviewCategory == "" {
		return DefaultReviewCategory
	}
	return set.ReviewCategory
}

// park moves the job's torrent out of Sonarr's category.
func (e *Engine) park(ctx context.Context, set store.Settings, j *store.Job) error {
	if e.Qbit == nil || j.DownloadID == "" {
		return errors.New("no qBittorrent access is set (CONSOLIDARR_QBIT_URL)")
	}
	cat := reviewCategory(set)
	tr, err := e.Qbit.Info(ctx, j.DownloadID)
	if err != nil {
		return err
	}
	if tr.Category == cat {
		return nil
	}
	if err := e.Qbit.EnsureCategory(ctx, cat); err != nil {
		return err
	}
	b, _ := json.Marshal(screenParking{From: tr.Category, Content: tr.ContentPath})
	e.St.SetKV(screenParkKey(j.ID), string(b)) // recorded first: a crash after the move must still know the way back
	e.St.SetKV(reviewCatKey(j.ID), tr.Category)
	if err := e.Qbit.Park(ctx, j.DownloadID, cat); err != nil {
		e.St.DeleteKV(screenParkKey(j.ID))
		return err
	}
	e.St.Event("info", fmt.Sprintf("%s S%02d: moved the torrent from %q to %q while the promo check has not passed", j.Title, j.Season, tr.Category, cat))
	return nil
}

func parkedNote(set store.Settings) string {
	return screenNote + "The torrent is in the " + reviewCategory(set) + " category meanwhile, so Sonarr leaves it alone"
}

// parkScreened parks a held pack and returns what to add to the hold message about it.
func (e *Engine) parkScreened(ctx context.Context, set store.Settings, j *store.Job) string {
	err := e.park(ctx, set, j)
	if err == nil {
		return parkedNote(set)
	}
	e.warnOften(fmt.Sprintf("screen-park:%d", j.ID), fmt.Sprintf("%s S%02d: could not move the held pack out of Sonarr's reach, so Sonarr may import it by itself: %v", j.Title, j.Season, err))
	return screenNote + "WARNING: the torrent could not be moved out of Sonarr's category, so Sonarr may import it by itself"
}

// screenPath is where a sampled file is now: parking may have moved the torrent's files.
func (e *Engine) screenPath(ctx context.Context, id int64, path string) string {
	p := e.parking(id)
	j, err := e.St.Job(id)
	if p == nil || p.Content == "" || e.Qbit == nil || err != nil {
		return path
	}
	tr, err := e.Qbit.Info(ctx, j.DownloadID)
	if err != nil || tr.ContentPath == "" {
		return path
	}
	if rest, ok := strings.CutPrefix(path, p.Content); ok && (rest == "" || rest[0] == '/') {
		return tr.ContentPath + rest
	}
	return path
}

// advanceParked drives a job whose torrent is parked, and therefore absent from Sonarr's queue. The caller holds the
// job's lock.
func (e *Engine) advanceParked(ctx context.Context, inst store.Instance, set store.Settings, j *store.Job, p screenParking) {
	r := e.Screen(j.ID)
	if set.ScreenURL != "" && r.pending() {
		if e.Qbit != nil { // a crash between recording and moving leaves it where Sonarr can see it
			if tr, err := e.Qbit.Info(ctx, j.DownloadID); err == nil && tr.Category == p.From {
				if err := e.Qbit.Park(ctx, j.DownloadID, reviewCategory(set)); err != nil {
					e.St.Event("warn", fmt.Sprintf("%s S%02d: could not park the held pack: %v", j.Title, j.Season, err))
				}
			}
		}
		e.resumeScreen(inst, set, j.ID, r)
		if msg := r.message() + parkedNote(set); j.Status != "holding" || j.Message != msg {
			j.Status, j.Message = "holding", msg
			_ = e.St.UpdateJob(*j)
		}
		return
	}
	if err := e.unpark(ctx, set, j, p); err != nil {
		e.warnOften(fmt.Sprintf("screen-unpark:%d", j.ID), fmt.Sprintf("%s S%02d: could not move the torrent back to %q: %v", j.Title, j.Season, p.From, err))
		return
	}
	j.Status, j.Message = "holding", "promo check passed; waiting for Sonarr to list the download again"
	_ = e.St.UpdateJob(*j)
}

// unpark returns a parked torrent to the category it came from, unless someone has since moved or removed it.
func (e *Engine) unpark(ctx context.Context, set store.Settings, j *store.Job, p screenParking) error {
	if e.Qbit == nil {
		return errors.New("no qBittorrent access is set")
	}
	tr, err := e.Qbit.Info(ctx, j.DownloadID)
	switch {
	case errors.Is(err, qbit.ErrNotFound):
	case err != nil:
		return err
	case tr.Category == reviewCategory(set):
		if err := e.Qbit.Park(ctx, j.DownloadID, p.From); err != nil {
			return err
		}
	}
	e.St.SetKV(screenUnparkKey(j.ID), fmt.Sprint(time.Now().Unix()))
	e.St.DeleteKV(screenParkKey(j.ID))
	return nil
}

func (e *Engine) justUnparked(id int64) bool {
	var at int64
	_, err := fmt.Sscan(e.St.KV(screenUnparkKey(id)), &at)
	return err == nil && time.Since(time.Unix(at, 0)) < screenUnparkWait
}

// setAsideParked moves a rejected or deleted job's parked torrent to its seed category. It returns where it is now.
func (e *Engine) setAsideParked(ctx context.Context, j store.Job) (string, error) {
	if e.Qbit == nil {
		return "", errors.New("the torrent is parked but no qBittorrent access is set")
	}
	tr, err := e.Qbit.Info(ctx, j.DownloadID)
	if errors.Is(err, qbit.ErrNotFound) {
		return "no longer in qBittorrent", nil
	}
	if err != nil {
		return "", err
	}
	return e.shelve(ctx, j, tr.Category)
}

// blocklistParked blocklists a parked pack through its grab history, as it has no queue item to remove.
func (e *Engine) blocklistParked(ctx context.Context, c *sonarr.Client, j store.Job) bool {
	history, err := c.GrabbedHistory(ctx, j.SeriesID, j.Season)
	if err != nil {
		return false
	}
	for _, h := range history {
		if h.ID != 0 && strings.EqualFold(h.DownloadID, j.DownloadID) {
			return c.MarkFailed(ctx, h.ID) == nil
		}
	}
	return false
}

// DeleteJob removes a job from the list, with what the promo check stored for it. A torrent the check had parked is
// set aside in its seed category, never deleted and never handed back to Sonarr unchecked.
func (e *Engine) DeleteJob(ctx context.Context, id int64, force bool) error {
	defer e.jobMu.lock(id)()
	j, jerr := e.St.Job(id)
	if err := e.St.DeleteJob(id, force); err != nil {
		return err
	}
	if jerr == nil && e.parking(id) != nil {
		if where, err := e.setAsideParked(ctx, j); err != nil {
			e.St.Event("warn", fmt.Sprintf("%s S%02d: deleted the job but its parked torrent stays where it is: %v", j.Title, j.Season, err))
		} else {
			e.St.Event("info", fmt.Sprintf("%s S%02d: deleted the job; the torrent was kept (%s)", j.Title, j.Season, where))
		}
	}
	e.clearScreen(id)
	return nil
}
