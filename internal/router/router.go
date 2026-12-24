// Package router implements Silo's request_router.v1 capability with Scryer:
// an approved request becomes a monitored title in Scryer, which then searches
// for it and hands the release to its download client.
package router

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/neilmc78/silo-plugin-request-scryer/internal/scryer"
	"github.com/neilmc78/silo-plugin-request-scryer/internal/seasonmap"
	"github.com/neilmc78/silo-plugin-request-scryer/internal/tmdb"
)

// Host-normalized target statuses.
const (
	statusQueued      = "queued"
	statusDownloading = "downloading"
	statusCompleted   = "completed"
	statusFailed      = "failed"
)

// Router serves RequestRouter.
type Router struct {
	pluginv1.UnimplementedRequestRouterServer

	// newClient builds the Scryer client for a connection. Tests point it at a
	// fake Scryer.
	newClient func(conn *pluginv1.RouterConnection) *scryer.Client
	now       func() time.Time

	// tmdbBase is TMDB's address, changed by tests.
	tmdbBase string
	tmdb     sync.Map // tmdb id -> cachedSeasons
	// tmdbFailed is when TMDB last failed to answer (Unix nanoseconds; 0: it
	// has answered since).
	tmdbFailed atomic.Int64
}

var _ pluginv1.RequestRouterServer = (*Router)(nil)

// New returns a router that talks to the Scryer servers Silo passes in.
func New() *Router {
	return &Router{
		newClient: func(conn *pluginv1.RouterConnection) *scryer.Client {
			return scryer.New(conn.GetBaseUrl(), conn.GetApiKey())
		},
		now: time.Now,
	}
}

// Fulfill adds the title to Scryer, monitored, and starts a search. Silo
// routes each quality tier to one server; Scryer's own quality profile decides
// the release, so every requested tier maps to the same Scryer title.
//
// A connection or key failure returns an error so Silo retries the submission.
// A failure Scryer explains (an unknown ID, say) fails the target instead,
// since retrying the same call would fail the same way.
func (r *Router) Fulfill(ctx context.Context, req *pluginv1.FulfillRequest) (*pluginv1.FulfillResponse, error) {
	resp := &pluginv1.FulfillResponse{}
	conns := req.GetConnections()
	if len(conns) == 0 {
		resp.Message = "no Scryer server configured"
		return resp, nil
	}
	conn := conns[0]
	client := r.newClient(conn)

	qualities := req.GetQualities()
	if len(qualities) == 0 {
		qualities = []*pluginv1.RequestedQuality{{}}
	}
	target := func(q *pluginv1.RequestedQuality, titleID, status, message string) *pluginv1.FulfillmentTarget {
		return &pluginv1.FulfillmentTarget{
			Quality:        q.GetId(),
			ConnectionId:   conn.GetId(),
			ExternalId:     titleID,
			Status:         status,
			ExternalStatus: status,
			Message:        message,
		}
	}

	d := req.GetRequest()
	series := d.GetMediaType() == "series"

	// A series request names the seasons wanted; one without any (TMDB lists no
	// aired season yet) asks for the whole series.
	seasons := d.GetSeasons()
	whole := series && len(seasons) == 0
	input := addTitleInput(d)
	if series && !whole {
		// The seasons are switched on once the title exists, so it is added
		// unmonitored and without monitor options (see MonitorSeasons).
		input.Monitored = false
		input.Options = nil
	}
	var gqlErr *scryer.GraphQLError
	// Silo's season numbers are TMDB's. They are read before anything is added,
	// so a TMDB failure leaves Scryer untouched and the request can be retried.
	var theirs []seasonmap.Season
	if series && !whole {
		var err error
		switch theirs, err = r.tmdbSeasonsOf(ctx, conn, d); {
		case errors.Is(err, tmdb.ErrKeyRefused):
			return nil, fmt.Errorf("could not match the seasons: %w; check the key in the plugin settings", err) // a setup problem: Silo retries
		case errors.Is(err, tmdb.ErrNotFound):
			for _, q := range qualities {
				resp.Targets = append(resp.Targets, target(q, "", statusFailed, "Could not match the seasons: "+err.Error()))
			}
			return resp, nil
		case err != nil:
			return nil, err // Silo retries the request
		}
	}
	var libraryNote string
	if series && !whole && d.GetIsAnime() && tmdbKey(conn) == "" {
		libraryNote = " Seasons not matched with TMDB (no TMDB token set); Silo's season numbers were used."
	}
	if choice := animeMovieLibrary(conn); choice != "" && isAnimeMovie(d) {
		id, err := client.LibraryID(ctx, "MOVIE", choice)
		switch {
		case err == nil:
			input.LibraryID = &id
		case errors.As(err, &gqlErr), errors.Is(err, scryer.ErrLibraryNotFound):
			// The library was deleted, or Scryer refused to list libraries. The
			// request still goes through, to the default movie library.
			libraryNote += " The chosen anime movies library could not be used; the title went to the default movie library."
		default:
			// Scryer could not be reached: Silo retries the request.
			return nil, err
		}
	}
	failed := func(titleID, message string) *pluginv1.FulfillResponse {
		for _, q := range qualities {
			resp.Targets = append(resp.Targets, target(q, titleID, statusFailed, message))
		}
		return resp
	}

	// A title is looked for in all the libraries of its kind before it is added:
	// Scryer matches existing titles within one library only, so a title Silo
	// calls anime but Scryer keeps in the Series library (or the reverse), or an
	// anime movie that is in the default movie library, would be added a second
	// time and downloaded twice. The monitor type options of a whole-series add
	// would also replace the settings of a title Scryer already has.
	existing := ""
	{
		var id string
		var err error
		if series {
			id, err = client.FindSeries(ctx, input.Facet, d.GetExternalIds()["tmdb"])
		} else {
			// Movies: every movie library, since an anime movie may already be in
			// the default one.
			id, err = client.FindTitle(ctx, input.Facet, d.GetExternalIds()["tmdb"])
		}
		switch {
		case errors.As(err, &gqlErr):
			// The lookup only prevents duplicates across libraries: without it
			// the title is added as before, and Scryer still matches it within
			// the target library.
			libraryNote += " Scryer did not let the plugin look the title up in its other libraries first."
		case err != nil:
			return nil, err
		}
		existing = id
	}
	// A series requested whole that Scryer already has is left alone, unless it
	// is unmonitored with no file: it would never download.
	var idle *scryer.Title
	if whole && existing != "" {
		title, err := client.Title(ctx, existing)
		switch {
		case err != nil:
			return nil, err
		case title != nil && !title.Monitored && len(title.MediaFiles) == 0:
			idle = title
		default:
			for _, q := range qualities {
				resp.Targets = append(resp.Targets, target(q, existing, statusQueued, "Already in Scryer; nothing to change."))
			}
			return resp, nil
		}
	}

	// Scryer refuses a tag that is not defined, so define the tags first. A
	// tag Scryer will not define is left off and the others are still used;
	// Scryer being unreachable retries the request instead, so the title is
	// not added untagged for good.
	tags := requestTags(conn, d)
	var tagNote string
	if len(tags) > 0 {
		use, dropped, err := client.EnsureTags(ctx, tags)
		if err != nil {
			return nil, err
		}
		if len(dropped) > 0 {
			tagNote = " Not tagged " + strings.Join(dropped, ", ") + ": Scryer would not define the tag (the API key needs the catalog-settings permission)."
		}
		tags = use
	}
	input.Tags = append(input.Tags, tags...)

	added := scryer.AddedTitle{ID: existing, Reused: true}
	if existing == "" {
		var err error
		added, err = client.AddTitle(ctx, input)
		switch {
		case errors.As(err, &gqlErr):
			return failed("", "Scryer could not add it: "+gqlErr.Error()), nil
		case err != nil:
			return nil, err
		}
	}
	titleID := added.ID

	// changed: the plugin changed something in Scryer, so the title is tagged
	// and searched. A new title is a change; for one Scryer already had it only
	// counts when the plugin had to switch something on.
	changed := !added.Reused
	hasFile := false
	// Silo gives Fulfill 60 seconds; the waits for a new title's seasons share
	// one budget well inside it, so running out ends in ErrNotLoaded (Silo
	// retries) instead of Silo cutting the call off part way.
	waitCtx, cancelWait := context.WithTimeout(ctx, seasonWaitBudget)
	defer cancelWait()
	var seasonNote string
	var coming []int32  // requested seasons Scryer can still add
	nothingYet := false // none of the requested seasons is in Scryer yet
	switch {
	case idle != nil:
		var regular []int32
		for _, col := range idle.Collections {
			if n, err := strconv.Atoi(col.Index); err == nil && n > 0 && col.Type == "SEASON" {
				regular = append(regular, int32(n))
			}
		}
		var err error
		if len(regular) > 0 {
			_, _, err = client.MonitorSeasons(waitCtx, titleID, regular, false)
			err = budgetSpent(ctx, err)
		}
		if err == nil {
			err = client.SetTitleMonitored(ctx, titleID)
		}
		switch {
		case errors.As(err, &gqlErr):
			return failed(titleID, "Scryer could not monitor it: "+gqlErr.Error()), nil
		case err != nil:
			return nil, err
		}
		changed = true
	case !series && added.Reused:
		// A movie Scryer already has is left alone when it has a file; without
		// one it has to be monitored, or the request would never download.
		title, err := client.Title(ctx, titleID)
		switch {
		case err != nil:
			return nil, err
		case title == nil:
			return failed(titleID, "The title was removed from Scryer."), nil
		case len(title.MediaFiles) > 0:
			hasFile = true
		case !title.Monitored:
			if err := client.SetTitleMonitored(ctx, titleID); err != nil {
				if errors.As(err, &gqlErr) {
					return failed(titleID, "Scryer could not monitor it: "+gqlErr.Error()), nil
				}
				return nil, err
			}
			changed = true
		}
	case series && !whole:
		mapped, err := matchSeasons(waitCtx, client, titleID, seasons, theirs, !added.Reused)
		var switched bool
		var missing []int32
		if err == nil {
			switched, missing, err = client.MonitorSeasons(waitCtx, titleID, mapped, !added.Reused)
		}
		if err == nil && added.Reused {
			// Episodes can be monitored in an unmonitored title, which downloads
			// nothing: the title is switched on when some are still missing.
			var idleTitle bool
			if idleTitle, err = monitorIfWaiting(waitCtx, client, titleID, mapped); idleTitle {
				switched = true
			}
		}
		err = budgetSpent(ctx, err)
		coming = comingSeasons(r.now(), theirs, missing)
		switch {
		case errors.Is(err, scryer.ErrSeasonNotFound) && len(coming) > 0:
			nothingYet = true // the request waits for Scryer to add them
		case errors.Is(err, scryer.ErrSeasonNotFound) && len(missing) > 0 && theirs != nil:
			return failed(titleID, "Not in Scryer, and not upcoming on TMDB: "+scryer.SeasonList(missing)+"."), nil
		case errors.As(err, &gqlErr), errors.Is(err, scryer.ErrSeasonNotFound):
			return failed(titleID, "Scryer could not monitor the seasons: "+err.Error()), nil
		case err != nil:
			return nil, err // Silo retries the request
		}
		changed = changed || switched
		// Scryer does not have the missing seasons: the others are requested all
		// the same.
		leftOut := missing
		if nothingYet {
			leftOut = slices.DeleteFunc(slices.Clone(missing), func(n int32) bool { return slices.Contains(coming, n) })
		}
		if len(leftOut) > 0 {
			seasonNote = " Left out, not in Scryer: " + scryer.SeasonList(leftOut) + "."
		}
		if len(coming) > 0 {
			// Scryer only monitors the new seasons of a monitored title.
			note, monitored, err := awaitSeasons(ctx, client, titleID, coming)
			switch {
			case errors.As(err, &gqlErr):
				return failed(titleID, "Scryer could not monitor it: "+gqlErr.Error()), nil
			case err != nil:
				return nil, err
			}
			changed = changed || monitored
			seasonNote += note
		}
	}

	// Scryer has no setting for the specials of a series, so a new series gets
	// them monitored only when the admin asks. Anime follow Scryer's own anime
	// setting, and a title Scryer already had keeps its own.
	if series && !d.GetIsAnime() && !added.Reused && monitorSeriesSpecials(conn) {
		if err := client.MonitorSpecials(waitCtx, titleID); err != nil && !errors.Is(budgetSpent(ctx, err), scryer.ErrNotLoaded) {
			// Out of time for the specials: the title is in place, so it is not
			// worth a retry (which would see it as existing anyway).
			if errors.As(err, &gqlErr) {
				return failed(titleID, "Scryer could not monitor the specials: "+gqlErr.Error()), nil
			}
			return nil, err
		}
	}

	// Scryer ignores the tags of an addTitle that finds the title already in the
	// library, so a title the plugin changed is tagged afterwards, when the admin
	// allows it: tags can drive Scryer's maintenance rules, and a rule on
	// silo-request must not reach the admin's own series because a user asked for
	// one of its seasons.
	if added.Reused && changed && len(tags) > 0 && tagExistingTitles(conn) {
		if err := client.UpdateTitleTags(ctx, titleID, tags); err != nil {
			tagNote = " Not tagged: " + shorten(err.Error(), 200) + "."
		}
	}

	message := "Added to Scryer; searching for a release."
	switch {
	case added.Reused && changed:
		message = "Monitored in Scryer; searching for a release."
	case added.Reused && series, added.Reused && hasFile:
		message = "Already in Scryer; nothing to change."
	case added.Reused:
		message = "Already in Scryer; searching for a release."
	}
	if nothingYet {
		message = "In Scryer, which does not have " + scryer.SeasonList(coming) + " yet."
	}
	if !nothingYet && (!added.Reused || changed || (added.Reused && !series && !hasFile)) {
		if err := startSearch(ctx, client, titleID); err != nil {
			// The title is monitored, so Scryer's own background search of what
			// is wanted still finds it.
			reason := "Scryer was busy with another search"
			if !errors.Is(err, scryer.ErrSearchBusy) {
				reason = shorten(err.Error(), 200)
			}
			message = strings.TrimSuffix(message, "; searching for a release.") +
				", but the search did not start (" + reason + "); Scryer's background search will pick it up."
		}
	}
	message += libraryNote + seasonNote + tagNote
	for _, q := range qualities {
		resp.Targets = append(resp.Targets, target(q, titleID, statusQueued, message))
	}
	return resp, nil
}

// monitorIfWaiting monitors an unmonitored title that has monitored episodes
// without a file in the given seasons.
func monitorIfWaiting(ctx context.Context, client *scryer.Client, titleID string, seasons []int32) (bool, error) {
	title, err := client.Title(ctx, titleID)
	if err != nil || title == nil || title.Monitored {
		return false, err
	}
	n, err := client.MissingMonitoredEpisodes(ctx, titleID, seasons)
	if err != nil || n == 0 {
		return false, err
	}
	return true, client.SetTitleMonitored(ctx, titleID)
}

// scryerLag is how long after a season's first episode Scryer may still lack it.
const scryerLag = 14 * 24 * time.Hour

// comingSeasons returns the missing seasons Scryer can still add: TMDB lists them
// without an air date, with one to come, or with one within scryerLag. A missing
// season has Silo's number (see seasonmap.Map). Without TMDB seasons nothing is
// known to be coming.
func comingSeasons(now time.Time, theirs []seasonmap.Season, missing []int32) []int32 {
	var coming []int32
	for _, n := range missing {
		i := slices.IndexFunc(theirs, func(s seasonmap.Season) bool { return s.Number == int(n) })
		if i >= 0 && (theirs[i].Start.IsZero() || theirs[i].Start.After(now.Add(-scryerLag))) {
			coming = append(coming, n)
		}
	}
	return coming
}

// awaitSeasons prepares a title for requested seasons Scryer does not have yet:
// the title is monitored, and the note says when its monitor type will leave
// them out. monitored reports that the title was switched on.
func awaitSeasons(ctx context.Context, client *scryer.Client, titleID string, missing []int32) (note string, monitored bool, err error) {
	title, err := client.Title(ctx, titleID)
	if err != nil || title == nil {
		return "", false, err
	}
	if !title.Monitored {
		if err := client.SetTitleMonitored(ctx, titleID); err != nil {
			return "", false, err
		}
		monitored = true
	}
	skips, err := client.SkipsNewSeasons(ctx, titleID)
	if err != nil || !skips {
		return "", monitored, err
	}
	return " Scryer will not monitor " + scryer.SeasonList(missing) + " by itself: change the title's monitoring in Scryer.", monitored, nil
}

// searchRetryBudget is how long Fulfill waits for Scryer to finish another
// search before it gives up on starting this one. Scryer runs one search at a
// time and a search of a series takes seconds to tens of seconds; the wait
// fits, with the season wait, in the 60 seconds Silo gives Fulfill.
var searchRetryBudget = 20 * time.Second

// startSearch asks Scryer to search a title and, while Scryer refuses because
// another search is running, asks again every scryer.SearchRetryPoll until the
// budget is spent. Any other error is returned at once.
func startSearch(ctx context.Context, client *scryer.Client, titleID string) error {
	waitCtx, cancel := context.WithTimeout(ctx, searchRetryBudget)
	defer cancel()
	for {
		err := client.Search(ctx, titleID)
		if !errors.Is(err, scryer.ErrSearchBusy) {
			return err
		}
		select {
		case <-waitCtx.Done():
			return err
		case <-time.After(scryer.SearchRetryPoll):
		}
	}
}

// configAnimeMoviesLibrary is the connection config key of the dropdown that
// picks the Scryer movie library for anime movies. Its value is the library's
// id, so renaming the library in Scryer does not break the choice; an empty
// value means the default movie library.
const configAnimeMoviesLibrary = "anime_movies_library"

// defaultMovieLibraryID is the id Scryer gives its default movie library.
const defaultMovieLibraryID = "movie_default_library"

func isAnimeMovie(d *pluginv1.RequestDescriptor) bool {
	return d.GetMediaType() == "movie" && d.GetIsAnime()
}

// animeMovieLibrary returns the chosen library for anime movies, or "" when
// none is chosen (anime movies then go to Scryer's default movie library).
func animeMovieLibrary(conn *pluginv1.RouterConnection) string {
	return strings.TrimSpace(conn.GetConfig().GetFields()[configAnimeMoviesLibrary].GetStringValue())
}

// configSeriesSpecials is the connection config key of the switch that monitors
// the specials of a new series; absent means off, as in Scryer.
const configSeriesSpecials = "monitor_series_specials"

func monitorSeriesSpecials(conn *pluginv1.RouterConnection) bool {
	return conn.GetConfig().GetFields()[configSeriesSpecials].GetBoolValue()
}

// configTMDBKey is the connection config key of the TMDB Read Access Token.
// Silo numbers seasons as TMDB does; Scryer can split or merge them (anime above
// all), and the token lets the plugin match them. Without it Silo's numbers are
// used as they are.
const configTMDBKey = "tmdb_api_key"

// tmdbKeyProblem says what is wrong with the TMDB key in the settings, or "". The
// key is optional; when set, only the API Read Access Token is accepted: it reads
// and cannot change anything, as the API key can.
func tmdbKeyProblem(key string) string {
	switch {
	case key == "":
		return "" // optional: series then use Silo's season numbers as they are
	case !tmdb.IsReadToken(key):
		return "The TMDB key in the plugin settings must be the API Read Access Token (it starts with \"eyJ\"), not the API key."
	}
	return ""
}

func tmdbKey(conn *pluginv1.RouterConnection) string {
	return strings.TrimSpace(conn.GetConfig().GetFields()[configTMDBKey].GetStringValue())
}

// tmdbTTL is how long a series' TMDB seasons are kept.
const tmdbTTL = 12 * time.Hour

type cachedSeasons struct {
	seasons []seasonmap.Season
	until   time.Time
}

// tmdbSeasonsOf reads the seasons of the requested series from TMDB; nil when
// the request carries no TMDB id or no token is set.
func (r *Router) tmdbSeasonsOf(ctx context.Context, conn *pluginv1.RouterConnection, d *pluginv1.RequestDescriptor) ([]seasonmap.Season, error) {
	tmdbID := d.GetExternalIds()["tmdb"]
	if tmdbID == "" || tmdbKey(conn) == "" {
		// No TMDB id, or no token: Silo's season numbers are used as they are,
		// which is right whenever Scryer numbers the seasons as TMDB does.
		return nil, nil
	}
	return r.tmdbSeasons(ctx, tmdbKey(conn), tmdbID)
}

// tmdbRetryAfter is how long status checks leave TMDB alone after it failed to
// answer.
const tmdbRetryAfter = 5 * time.Minute

// errTMDBSkipped means a status check did not ask TMDB because it failed to
// answer a short while ago.
var errTMDBSkipped = errors.New("TMDB failed a short while ago; not asked again yet")

// statusSeasonsOf is tmdbSeasonsOf for a status check. Silo checks every open
// request every few minutes, and a TMDB that does not answer would make each
// check wait for the client's timeout, so after a failure only the seasons
// already cached are used until tmdbRetryAfter has passed. Fulfill does not use
// this: it always asks, so nothing is added with unmatched season numbers.
func (r *Router) statusSeasonsOf(ctx context.Context, conn *pluginv1.RouterConnection, d *pluginv1.RequestDescriptor) ([]seasonmap.Season, error) {
	id := d.GetExternalIds()["tmdb"]
	failed := r.tmdbFailed.Load()
	waiting := failed != 0 && r.now().Before(time.Unix(0, failed).Add(tmdbRetryAfter))
	if waiting && id != "" && tmdbKey(conn) != "" {
		if v, ok := r.tmdb.Load(id); !ok || !r.now().Before(v.(cachedSeasons).until) {
			return nil, errTMDBSkipped
		}
	}
	return r.tmdbSeasonsOf(ctx, conn, d)
}

// matchSeasons turns the TMDB season numbers Silo asked for into Scryer season
// numbers, by air date and episode count (see seasonmap). With no TMDB seasons
// the numbers are used as they are.
func matchSeasons(ctx context.Context, client *scryer.Client, titleID string, seasons []int32, theirs []seasonmap.Season, newTitle bool) ([]int32, error) {
	if theirs == nil || len(seasons) == 0 {
		return seasons, nil
	}
	ours, err := client.SeasonStarts(ctx, titleID, newTitle)
	if err != nil {
		return nil, err
	}
	return seasonmap.Map(seasons, theirs, ours), nil
}

func (r *Router) tmdbSeasons(ctx context.Context, key, tmdbID string) ([]seasonmap.Season, error) {
	if v, ok := r.tmdb.Load(tmdbID); ok && r.now().Before(v.(cachedSeasons).until) {
		return v.(cachedSeasons).seasons, nil
	}
	seasons, err := tmdb.New(r.tmdbBase, key).Seasons(ctx, tmdbID)
	if err != nil {
		// A refused token and an unknown series are answers, and quick ones; a
		// call the caller gave up on says nothing about TMDB.
		if !errors.Is(err, tmdb.ErrKeyRefused) && !errors.Is(err, tmdb.ErrNotFound) && ctx.Err() == nil {
			r.tmdbFailed.Store(r.now().UnixNano())
		}
		return nil, err
	}
	r.tmdbFailed.Store(0)
	now := r.now()
	r.tmdb.Range(func(k, v any) bool { // drop expired entries: the process lives long
		if !now.Before(v.(cachedSeasons).until) {
			r.tmdb.Delete(k)
		}
		return true
	})
	r.tmdb.Store(tmdbID, cachedSeasons{seasons: seasons, until: now.Add(tmdbTTL)})
	return seasons, nil
}

// seasonWaitBudget is how long one Fulfill may wait for Scryer to load a new
// title's seasons, across all its waits. Silo cuts Fulfill off at 60 seconds.
var seasonWaitBudget = 30 * time.Second

// budgetSpent turns the end of the season wait budget into ErrNotLoaded, which
// Silo retries; the request's own context ending is passed on as it is.
func budgetSpent(ctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("%w (waited %s)", scryer.ErrNotLoaded, seasonWaitBudget)
	}
	return err
}

// configTagExistingTitles is the connection config key of the switch that also
// tags titles Scryer already had, when a request changed them; absent means off.
const configTagExistingTitles = "tag_existing_titles"

func tagExistingTitles(conn *pluginv1.RouterConnection) bool {
	return conn.GetConfig().GetFields()[configTagExistingTitles].GetBoolValue()
}

// configTagTitles is the connection config key of the switch that tags the
// titles the plugin adds; absent means off, so nothing changes until the admin
// chooses it.
const configTagTitles = "tag_titles"

// requestTags returns the tags for a requested title: a common one to find
// every Silo request, and one for the requester. Scryer stores labels lowercase
// with whitespace collapsed, so they are built that way.
func requestTags(conn *pluginv1.RouterConnection, d *pluginv1.RequestDescriptor) []string {
	if !conn.GetConfig().GetFields()[configTagTitles].GetBoolValue() {
		return nil
	}
	tags := []string{"silo-request"}
	if user := userTag(d); user != "" {
		tags = append(tags, user)
	}
	return tags
}

// maxUserTagLength caps the username part of a requester tag.
const maxUserTagLength = 40

// userTag returns the requester's tag, silo-user-<name>, or "" when the
// request names nobody. Silo usernames are free text and can be email
// addresses, so the name keeps to lowercase letters, digits and single
// dashes, an address is cut at the @ so it never ends up in Scryer, and a
// name with nothing usable left falls back to the Silo account id. The tag
// names the account: every profile on it shares the tag, and renaming the
// account starts a new one.
func userTag(d *pluginv1.RequestDescriptor) string {
	name := strings.ToLower(strings.TrimSpace(d.GetRequesterUsername()))
	if at := strings.IndexByte(name, '@'); at > 0 {
		name = name[:at]
	}
	var b strings.Builder
	dash := false
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > maxUserTagLength {
		slug = strings.TrimRight(slug[:maxUserTagLength], "-")
	}
	if slug == "" {
		id := d.GetRequesterUserId()
		if id <= 0 {
			return ""
		}
		slug = strconv.FormatInt(id, 10)
	}
	return "silo-user-" + slug
}

// shorten cuts s to at most n bytes, on a rune boundary.
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func addTitleInput(d *pluginv1.RequestDescriptor) scryer.AddTitle {
	in := scryer.AddTitle{
		Name:      d.GetTitle(),
		Facet:     "MOVIE",
		Monitored: true,
		Tags:      []string{},
	}
	if d.GetMediaType() == "series" {
		in.Facet = "SERIES"
		if d.GetIsAnime() {
			in.Facet = "ANIME"
		}
		// Scryer would monitor every episode of a title added without options
		// (it ignores the library's default), so say what a request wants:
		// what is missing and what is to come.
		in.Options = &scryer.TitleOptions{MonitorType: "MISSING_AND_FUTURE_EPISODES"}
	}
	if y := int(d.GetYear()); y > 0 {
		in.Year = &y
	}
	ids := d.GetExternalIds()
	if v, err := strconv.ParseInt(strings.TrimSpace(ids["tmdb"]), 10, 64); err == nil && v > 0 {
		in.TmdbID = &v
	}
	if v := strings.TrimSpace(ids["tvdb"]); v != "" && v != "0" {
		in.TvdbID = &v
	}
	if v := strings.TrimSpace(ids["imdb"]); strings.HasPrefix(v, "tt") {
		in.ImdbID = &v
	}
	return in
}

// CheckStatus reports each target from its Scryer title: downloading while
// Scryer has downloads in flight, completed once it has files, queued while it
// is still looking, failed once the title is gone from Scryer.
func (r *Router) CheckStatus(ctx context.Context, req *pluginv1.CheckStatusRequest) (*pluginv1.CheckStatusResponse, error) {
	conns := map[string]*pluginv1.RouterConnection{}
	for _, c := range req.GetConnections() {
		conns[c.GetId()] = c
	}
	resp := &pluginv1.CheckStatusResponse{}
	// Silo sends one target per quality, and they usually share the Scryer
	// title: each title is read and judged once per call.
	states := map[string]titleState{}
	for _, t := range req.GetTargets() {
		st := &pluginv1.TargetStatus{Quality: t.GetQuality(), ConnectionId: t.GetConnectionId()}
		conn, ok := conns[t.GetConnectionId()]
		if !ok || t.GetExternalId() == "" {
			st.Status, st.Message = statusFailed, "The Scryer server for this request is gone."
			resp.Statuses = append(resp.Statuses, st)
			continue
		}
		key := t.GetConnectionId() + "/" + t.GetExternalId()
		state, seen := states[key]
		if !seen {
			var err error
			state, err = r.readState(ctx, conn, t.GetExternalId(), req.GetRequest())
			if err != nil {
				// Silo keeps the target as it is and asks again next pass.
				return nil, err
			}
			states[key] = state
		}
		r.describe(st, state.title, state.seasons, state.complete)
		resp.Statuses = append(resp.Statuses, st)
	}
	return resp, nil
}

// titleState is what CheckStatus needs to know about a Scryer title.
type titleState struct {
	title    *scryer.Title // nil: Scryer no longer has it
	seasons  []int32       // the requested seasons, in Scryer's numbers
	complete bool          // every monitored episode in them has a file
	// upcoming: a requested season has not aired yet.
	upcoming bool
	// unmatched: a TMDB token is set but the seasons could not be matched, so
	// the request is not judged complete (Scryer's season 1 alone can be done
	// while the rest of TMDB's season 1 is missing).
	unmatched bool
}

// readState reads a title and judges the requested seasons.
func (r *Router) readState(ctx context.Context, conn *pluginv1.RouterConnection, titleID string, d *pluginv1.RequestDescriptor) (titleState, error) {
	var state titleState
	title, err := r.newClient(conn).Title(ctx, titleID)
	if err != nil {
		return state, err
	}
	state.title = title
	if d.GetMediaType() == "series" {
		state.seasons = d.GetSeasons()
		// The status only needs the seasons; if they cannot be matched now
		// (TMDB down, say) the numbers are used rather than guessing a failure.
		if theirs, err := r.statusSeasonsOf(ctx, conn, d); err == nil {
			state.upcoming = title != nil && hasUpcoming(r.now(), title, d.GetSeasons(), theirs)
			if mapped, err := matchSeasons(ctx, r.newClient(conn), titleID, state.seasons, theirs, false); err == nil {
				state.seasons = mapped
			} else {
				state.unmatched = true
			}
		} else if !errors.Is(err, tmdb.ErrNotFound) {
			// A series TMDB does not know has nothing to match against.
			state.unmatched = true
		}
	}
	// A season with a file may still have monitored episodes to come, so when
	// every requested season has some file the episodes are counted.
	if len(state.seasons) > 0 && title != nil && !state.unmatched && !state.upcoming && progressOf(title.Queue, r.now()) == nil && seasonsHaveFiles(title, state.seasons) {
		missing, err := r.newClient(conn).MissingMonitoredEpisodes(ctx, titleID, state.seasons)
		if err != nil {
			return state, err
		}
		state.complete = missing == 0
	}
	return state, nil
}

// hasUpcoming reports whether a requested season (TMDB's numbers) has not aired
// yet, so the request cannot be done. The number says nothing about a season with
// a date to come: Scryer can use it for part of an earlier TMDB season. A season
// without a date is upcoming unless Scryer has one with its number. Without TMDB
// seasons nothing is known to be upcoming.
func hasUpcoming(now time.Time, title *scryer.Title, requested []int32, theirs []seasonmap.Season) bool {
	for _, n := range requested {
		i := slices.IndexFunc(theirs, func(s seasonmap.Season) bool { return s.Number == int(n) })
		if i < 0 {
			continue
		}
		if start := theirs[i].Start; !start.IsZero() {
			if start.After(now) {
				return true
			}
			continue
		}
		if !slices.ContainsFunc(title.Collections, func(col scryer.Collection) bool { return col.Index == strconv.Itoa(int(n)) }) {
			return true
		}
	}
	return false
}

// seasonsHaveFiles reports whether every requested season Scryer has got at
// least one file. A season Scryer does not have (yet) is left out, as the request
// leaves it out; with none of them in Scryer there is nothing to wait for. It is
// only the first test of a season being done: see MissingMonitoredEpisodes.
func seasonsHaveFiles(title *scryer.Title, seasons []int32) bool {
	found := false
	for _, n := range seasons {
		i := slices.IndexFunc(title.Collections, func(col scryer.Collection) bool { return col.Index == strconv.Itoa(int(n)) })
		if i < 0 {
			continue
		}
		found = true
		if col := title.Collections[i]; col.EpisodesOwned == nil || *col.EpisodesOwned == 0 {
			return false
		}
	}
	return found
}

// describe sets a target's status from its Scryer title. complete is whether the
// requested seasons are done: every monitored episode in them has a file.
func (r *Router) describe(st *pluginv1.TargetStatus, title *scryer.Title, seasons []int32, complete bool) {
	switch {
	case title == nil:
		st.Status, st.Message = statusFailed, "The title was removed from Scryer."
	case progressOf(title.Queue, r.now()) != nil:
		st.Status = statusDownloading
		st.Progress = progressOf(title.Queue, r.now())
	case len(seasons) > 0 && complete:
		st.Status = statusCompleted
	case len(seasons) == 0 && len(title.MediaFiles) > 0:
		st.Status = statusCompleted
	case !title.Monitored:
		st.Status = statusQueued
		st.Wording = &pluginv1.RequestStatusWording{
			Label:  "Not monitored",
			Detail: "Scryer isn't looking for it. Monitor it in Scryer to resume.",
		}
	default:
		st.Status = statusQueued
	}
	st.ExternalStatus = st.Status
}

// phaseRank orders download phases as the host combines them.
var phaseRank = map[string]int{
	"import_blocked": 6, "stalled": 5, "downloading": 4, "importing": 3, "paused": 2, "queued": 1,
}

// progressOf sums Scryer's live downloads for a title, or returns nil when
// none are in flight.
func progressOf(items []scryer.QueueItem, now time.Time) *pluginv1.DownloadProgress {
	p := &pluginv1.DownloadProgress{}
	sizeKnown := true
	var latest time.Time
	for _, item := range items {
		phase := phaseOf(item.DisplayState)
		if phase == "" {
			continue
		}
		p.Downloads++
		if phaseRank[phase] > phaseRank[p.Phase] {
			p.Phase = phase
		}
		if item.SizeBytes == nil || *item.SizeBytes <= 0 {
			sizeKnown = false
		} else {
			done := min(max(item.ProgressPercent, 0), 100)
			p.BytesTotal += *item.SizeBytes
			p.BytesLeft += *item.SizeBytes * int64(100-done) / 100
		}
		if item.RemainingSeconds != nil && *item.RemainingSeconds > 0 {
			if eta := now.Add(time.Duration(*item.RemainingSeconds) * time.Second); eta.After(latest) {
				latest = eta
			}
		}
	}
	if p.Downloads == 0 {
		return nil
	}
	if !sizeKnown {
		p.BytesTotal, p.BytesLeft = 0, 0
	}
	if !latest.IsZero() {
		p.EstimatedCompletion = timestamppb.New(latest)
	}
	return p
}

// phaseOf maps Scryer's download display state to the host's phases; "" means
// the item is not a live download for the title.
func phaseOf(displayState string) string {
	switch displayState {
	case "QUEUED":
		return "queued"
	case "DOWNLOADING":
		return "downloading"
	case "PAUSED":
		return "paused"
	case "POST_PROCESSING", "COMPLETED", "IMPORTING", "IMPORT_PENDING":
		return "importing"
	case "WARNING", "FAILED":
		return "stalled"
	case "IMPORT_BLOCKED", "IMPORT_FAILED":
		return "import_blocked"
	}
	return "" // IMPORTED_SEEDING, IGNORED, REMOVING and anything newer
}

// TestConnection checks Scryer's URL and API key.
func (r *Router) TestConnection(ctx context.Context, req *pluginv1.TestConnectionRequest) (*pluginv1.TestConnectionResponse, error) {
	err := r.newClient(req.GetConnection()).Me(ctx)
	switch {
	case err == nil:
		return r.testTMDB(ctx, tmdbKey(req.GetConnection())), nil
	case errors.Is(err, scryer.ErrUnauthorized):
		return &pluginv1.TestConnectionResponse{Message: "Scryer refused the API key. Create a key in Scryer under your profile's API keys."}, nil
	default:
		return &pluginv1.TestConnectionResponse{Message: "Could not reach Scryer: " + err.Error()}, nil
	}
}

// testTMDB finishes a connection test that reached Scryer by checking the TMDB
// token, if one is set. A token that cannot work fails the test, since series
// requests would not go through with it; a TMDB that cannot be asked does not.
func (r *Router) testTMDB(ctx context.Context, key string) *pluginv1.TestConnectionResponse {
	const connected = "Connected to Scryer."
	if key == "" {
		return &pluginv1.TestConnectionResponse{Ok: true, Message: connected}
	}
	if problem := tmdbKeyProblem(key); problem != "" {
		return &pluginv1.TestConnectionResponse{Message: connected + " " + problem}
	}
	switch err := tmdb.New(r.tmdbBase, key).CheckToken(ctx); {
	case err == nil:
		return &pluginv1.TestConnectionResponse{Ok: true, Message: connected + " TMDB accepted the token."}
	case errors.Is(err, tmdb.ErrKeyRefused):
		return &pluginv1.TestConnectionResponse{Message: connected + " TMDB refused the API Read Access Token; check it in the plugin settings."}
	default:
		return &pluginv1.TestConnectionResponse{Ok: true, Message: connected + " The TMDB token could not be checked: " + shorten(err.Error(), 200)}
	}
}

// ListConfigOptions offers Scryer's movie libraries for the anime movies
// dropdown. When Scryer cannot be read (bad key, no permission, unreachable)
// it offers nothing and anime movies keep going to the default library.
func (r *Router) ListConfigOptions(ctx context.Context, req *pluginv1.ListConfigOptionsRequest) (*pluginv1.ListConfigOptionsResponse, error) {
	resp := &pluginv1.ListConfigOptionsResponse{}
	libs, err := r.newClient(req.GetConnection()).Libraries(ctx, "MOVIE")
	if err != nil {
		return resp, nil
	}
	// Silo's form fills an empty dynamic choice with the first option, so the
	// first option must be the one that leaves anime movies in the default movie
	// library: that library itself, named as such, when the key can list it,
	// otherwise a stand-in with an empty value.
	list := &pluginv1.ConfigOptionList{}
	for _, l := range libs {
		if l.ID == defaultMovieLibraryID {
			list.Options = append(list.Options, &pluginv1.ConfigOption{Value: l.ID, Label: l.Name + " (Scryer's default movie library)"})
		}
	}
	if len(list.Options) == 0 {
		list.Options = append(list.Options, &pluginv1.ConfigOption{Value: "", Label: "Scryer's default movie library"})
	}
	for _, l := range libs {
		if l.ID != defaultMovieLibraryID {
			list.Options = append(list.Options, &pluginv1.ConfigOption{Value: l.ID, Label: l.Name})
		}
	}
	resp.OptionsByField = map[string]*pluginv1.ConfigOptionList{configAnimeMoviesLibrary: list}
	return resp, nil
}

// Validate checks the TMDB key: it is optional, and when set only the API Read
// Access Token is accepted. The anime movies library is not checked here; one that has
// gone is handled when a request is fulfilled.
func (r *Router) Validate(_ context.Context, req *pluginv1.ValidateRequest) (*pluginv1.ValidateResponse, error) {
	resp := &pluginv1.ValidateResponse{}
	if msg := tmdbKeyProblem(tmdbKey(req.GetConnection())); msg != "" {
		resp.FieldErrors = map[string]string{configTMDBKey: msg}
	}
	return resp, nil
}
