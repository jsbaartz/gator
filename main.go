package main

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"example.com/gator/internal/config"
	"example.com/gator/internal/database"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

type state struct {
	db  *database.Queries
	cfg *config.Config
}

type command struct {
	name string
	args []string
}

type commands struct {
	handlers map[string]func(*state, command) error
}

type RSSFeed struct {
	XMLName xml.Name `xml:"rss"`
	Channel struct {
		Title       string `xml:"title"`
		Description string `xml:"description"`
		Link        string `xml:"link"`
		Item        []struct {
			Title       string `xml:"title"`
			Description string `xml:"description"`
			Link        string `xml:"link"`
			PubDate     string `xml:"pubDate"`
			GUID        string `xml:"guid"`
		} `xml:"item"`
	} `xml:"channel"`
}

func (c *commands) register(name string, f func(*state, command) error) {
	c.handlers[name] = f
}

func (c *commands) run(s *state, cmd command) error {
	handler, ok := c.handlers[cmd.name]
	if !ok {
		return fmt.Errorf("unknown command: %s", cmd.name)
	}
	return handler(s, cmd)
}

func handlerLogin(s *state, cmd command) error {
	if len(cmd.args) < 1 {
		return fmt.Errorf("login requires a username")
	}
	name := cmd.args[0]

	_, err := s.db.GetUser(context.Background(), name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			fmt.Fprintf(os.Stderr, "user %q does not exist\n", name)
			os.Exit(1)
		}
		return fmt.Errorf("error checking user: %w", err)
	}

	if err := s.cfg.SetUser(name); err != nil {
		return fmt.Errorf("error setting user in config: %w", err)
	}

	fmt.Printf("User has been set to %s\n", name)
	return nil
}

func handlerRegister(s *state, cmd command) error {
	if len(cmd.args) < 1 {
		return fmt.Errorf("register requires a username")
	}
	name := cmd.args[0]

	ctx := context.Background()

	_, err := s.db.GetUser(ctx, name)
	if err == nil {
		fmt.Fprintf(os.Stderr, "user %q already exists\n", name)
		os.Exit(1)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("error checking existing user: %w", err)
	}

	now := time.Now().UTC()

	user, err := s.db.CreateUser(ctx, database.CreateUserParams{
		ID:        uuid.New(),
		CreatedAt: now,
		UpdatedAt: now,
		Name:      name,
	})
	if err != nil {
		return fmt.Errorf("error creating user: %w", err)
	}

	if err := s.cfg.SetUser(name); err != nil {
		return fmt.Errorf("error setting user in config: %w", err)
	}

	fmt.Printf("User %s created\n", name)
	log.Printf("DEBUG user: %+v\n", user)
	return nil
}

func handlerReset(s *state, cmd command) error {
	if len(cmd.args) != 0 {
		return fmt.Errorf("reset takes no arguments")
	}

	if err := s.db.DeleteAllUsers(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "failed to reset users:", err)
		os.Exit(1)
	}

	fmt.Println("All users deleted successfully")
	return nil
}

func handlerUsers(s *state, cmd command) error {
	if len(cmd.args) != 0 {
		return fmt.Errorf("users takes no arguments")
	}

	users, err := s.db.GetUsers(context.Background())
	if err != nil {
		return fmt.Errorf("error getting users: %w", err)
	}

	current := s.cfg.CurrentUserName

	for _, u := range users {
		if u.Name == current {
			fmt.Printf("* %s (current)\n", u.Name)
		} else {
			fmt.Printf("* %s\n", u.Name)
		}
	}

	return nil
}

func fetchFeed(ctx context.Context, feedURL string) (*RSSFeed, error) {
	// Build request with context
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", "gator")

	// Execute request
	client := &http.Client{
		Timeout: 15 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("bad status: %s: %s", resp.Status, string(b))
	}

	// Read body
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	// Unmarshal XML
	var feed RSSFeed
	if err := xml.Unmarshal(body, &feed); err != nil {
		return nil, fmt.Errorf("unmarshal xml: %w", err)
	}

	// Unescape HTML entities in channel + items
	feed.Channel.Title = html.UnescapeString(feed.Channel.Title)
	feed.Channel.Description = html.UnescapeString(feed.Channel.Description)

	for i := range feed.Channel.Item {
		feed.Channel.Item[i].Title = html.UnescapeString(feed.Channel.Item[i].Title)
		feed.Channel.Item[i].Description = html.UnescapeString(feed.Channel.Item[i].Description)
	}

	return &feed, nil
}

func scrapeFeeds(s *state) error {
	ctx := context.Background()

	feed, err := s.db.GetNextFeedToFetch(ctx)
	if err != nil {
		return fmt.Errorf("get next feed to fetch: %w", err)
	}

	// Mark as fetched before fetching
	if err := s.db.MarkFeedFetched(ctx, feed.ID); err != nil {
		return fmt.Errorf("mark feed fetched: %w", err)
	}

	fmt.Printf("Fetching: %s (%s)\n", feed.Name, feed.Url)

	rss, err := fetchFeed(ctx, feed.Url)
	if err != nil {
		return fmt.Errorf("fetch feed %q: %w", feed.Url, err)
	}

	for _, item := range rss.Channel.Item {
		title := strings.TrimSpace(item.Title)
		postURL := strings.TrimSpace(item.Link)
		desc := strings.TrimSpace(item.Description)

		if title == "" || postURL == "" {
			// skip garbage items
			continue
		}

		publishedAt, perr := parsePublishedAt(item.PubDate)
		if perr != nil {
			// not fatal; log and continue with NULL published_at
			log.Printf("warn: %v (feed=%s url=%s)", perr, feed.Name, postURL)
		}

		now := time.Now().UTC()

		_, err := s.db.CreatePost(ctx, database.CreatePostParams{
			ID:          uuid.New(),
			CreatedAt:   now,
			UpdatedAt:   now,
			Title:       title,
			Url:         postURL,
			Description: sql.NullString{String: desc, Valid: desc != ""},
			PublishedAt: publishedAt,
			FeedID:      feed.ID,
		})

		if err != nil {
			// Ignore duplicate URL errors
			// Postgres unique violation is SQLSTATE 23505
			if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "23505" {
				continue
			}
			log.Printf("error creating post (feed=%s url=%s): %v", feed.Name, postURL, err)
		}
	}

	return nil
}

func middlewareLoggedIn(
	handler func(s *state, cmd command, user database.User) error,
) func(*state, command) error {
	return func(s *state, cmd command) error {
		// Read current user from config
		current := s.cfg.CurrentUserName
		if current == "" {
			fmt.Fprintln(os.Stderr, "no user logged in")
			os.Exit(1)
		}

		// Load user from DB
		user, err := s.db.GetUser(context.Background(), current)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				fmt.Fprintln(os.Stderr, "no user logged in")
				os.Exit(1)
			}
			return fmt.Errorf("error getting current user: %w", err)
		}

		// Call the wrapped handler
		return handler(s, cmd, user)
	}
}

func handlerAgg(s *state, cmd command) error {
	if len(cmd.args) != 1 {
		return fmt.Errorf("usage: agg <time_between_reqs>")
	}

	timeBetweenRequests, err := time.ParseDuration(cmd.args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "invalid duration:", err)
		os.Exit(1)
	}

	fmt.Printf("Collecting feeds every %s\n", timeBetweenRequests)

	ticker := time.NewTicker(timeBetweenRequests)
	defer ticker.Stop()

	for ; ; <-ticker.C {
		if err := scrapeFeeds(s); err != nil {
			// Don’t exit on one bad feed; keep the loop running
			fmt.Fprintln(os.Stderr, err)
		}
	}
}

func handlerBrowse(s *state, cmd command, user database.User) error {
	limit := int32(2)

	if len(cmd.args) > 1 {
		return fmt.Errorf("usage: browse [limit]")
	}
	if len(cmd.args) == 1 {
		n, err := strconv.Atoi(cmd.args[0])
		if err != nil || n < 1 {
			return fmt.Errorf("limit must be a positive integer")
		}
		limit = int32(n)
	}

	ctx := context.Background()

	posts, err := s.db.GetPostsForUser(ctx, database.GetPostsForUserParams{
		UserID: user.ID,
		Limit:  limit,
	})
	if err != nil {
		return fmt.Errorf("get posts for user: %w", err)
	}

	for _, p := range posts {
		// p is likely database.GetPostsForUserRow with FeedName field
		fmt.Printf("* %s\n", p.Title)
		fmt.Printf("  %s\n", p.Url)
		fmt.Printf("  (%s)\n", p.FeedName)

		if p.PublishedAt.Valid {
			fmt.Printf("  published: %s\n", p.PublishedAt.Time.Format(time.RFC1123))
		}
		if p.Description.Valid && p.Description.String != "" {
			fmt.Printf("  %s\n", p.Description.String)
		}
	}

	return nil
}

func handlerAddFeed(s *state, cmd command, user database.User) error {
	if len(cmd.args) < 2 {
		return fmt.Errorf("usage: addfeed <name> <url>")
	}

	name := cmd.args[0]
	url := cmd.args[1]

	ctx := context.Background()
	now := time.Now().UTC()

	feed, err := s.db.CreateFeed(ctx, database.CreateFeedParams{
		ID:        uuid.New(),
		CreatedAt: now,
		UpdatedAt: now,
		Name:      name,
		Url:       url,
		UserID:    user.ID,
	})
	if err != nil {
		return fmt.Errorf("error creating feed: %w", err)
	}

	// Auto-follow
	_, err = s.db.CreateFeedFollow(ctx, database.CreateFeedFollowParams{
		ID:        uuid.New(),
		CreatedAt: now,
		UpdatedAt: now,
		UserID:    user.ID,
		FeedID:    feed.ID,
	})
	if err != nil {
		return fmt.Errorf("feed created but failed to auto-follow: %w", err)
	}

	fmt.Println("Feed created:")
	fmt.Printf("  id: %s\n", feed.ID)
	fmt.Printf("  created_at: %s\n", feed.CreatedAt)
	fmt.Printf("  updated_at: %s\n", feed.UpdatedAt)
	fmt.Printf("  name: %s\n", feed.Name)
	fmt.Printf("  url: %s\n", feed.Url)
	fmt.Printf("  user_id: %s\n", feed.UserID)

	return nil
}

func handlerFeeds(s *state, cmd command) error {
	if len(cmd.args) != 0 {
		return fmt.Errorf("feeds takes no arguments")
	}

	ctx := context.Background()

	feeds, err := s.db.GetFeeds(ctx)
	if err != nil {
		return fmt.Errorf("error getting feeds: %w", err)
	}

	for _, f := range feeds {
		fmt.Printf("* %s\n", f.Name)
		fmt.Printf("  %s\n", f.Url)
		fmt.Printf("  added by: %s\n", f.UserName)
	}

	return nil
}

func handlerFollow(s *state, cmd command, user database.User) error {
	if len(cmd.args) != 1 {
		return fmt.Errorf("usage: follow <url>")
	}
	feedURL := cmd.args[0]
	ctx := context.Background()

	feed, err := s.db.GetFeedByURL(ctx, feedURL)
	if err != nil {
		return fmt.Errorf("feed not found for url %q: %w", feedURL, err)
	}

	now := time.Now().UTC()

	ff, err := s.db.CreateFeedFollow(ctx, database.CreateFeedFollowParams{
		ID:        uuid.New(),
		CreatedAt: now,
		UpdatedAt: now,
		UserID:    user.ID,
		FeedID:    feed.ID,
	})
	if err != nil {
		return fmt.Errorf("error creating feed follow: %w", err)
	}

	fmt.Printf("%s is now following %s\n", ff.UserName, ff.FeedName)
	return nil
}

func handlerFollowing(s *state, cmd command, user database.User) error {
	if len(cmd.args) != 0 {
		return fmt.Errorf("following takes no arguments")
	}
	ctx := context.Background()

	follows, err := s.db.GetFeedFollowsForUser(ctx, user.ID)
	if err != nil {
		return fmt.Errorf("error getting feed follows: %w", err)
	}

	for _, f := range follows {
		fmt.Printf("* %s\n", f.FeedName)
	}
	return nil
}

func handlerUnfollow(s *state, cmd command, user database.User) error {
	if len(cmd.args) != 1 {
		return fmt.Errorf("usage: unfollow <url>")
	}
	feedURL := cmd.args[0]
	ctx := context.Background()

	feed, err := s.db.GetFeedByURL(ctx, feedURL)
	if err != nil {
		return fmt.Errorf("feed not found for url %q: %w", feedURL, err)
	}

	if err := s.db.DeleteFeedFollow(ctx, database.DeleteFeedFollowParams{
		UserID: user.ID,
		FeedID: feed.ID,
	}); err != nil {
		return fmt.Errorf("error unfollowing: %w", err)
	}

	fmt.Printf("%s unfollowed %s\n", user.Name, feed.Name)
	return nil
}

func parsePublishedAt(s string) (sql.NullTime, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return sql.NullTime{Valid: false}, nil
	}

	// Common RSS/Atom date formats to try
	layouts := []string{
		time.RFC1123Z, // "Mon, 02 Jan 2006 15:04:05 -0700"
		time.RFC1123,  // "Mon, 02 Jan 2006 15:04:05 MST"
		time.RFC3339,  // "2006-01-02T15:04:05Z07:00"
		time.RFC3339Nano,
		"2006-01-02T15:04:05Z0700", // occasional variant
		"2006-01-02",               // date only
	}

	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return sql.NullTime{Time: t.UTC(), Valid: true}, nil
		}
	}

	// Not fatal: return invalid but also return an error so caller can log it if desired
	return sql.NullTime{Valid: false}, fmt.Errorf("unrecognized published_at format: %q", s)
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "not enough arguments provided")
		os.Exit(1)
	}

	cfg, err := config.Read()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	dbURL := cfg.DBURL

	db, err := sql.Open("postgres", dbURL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error opening db:", err)
		os.Exit(1)
	}
	defer db.Close()

	// Verify the connection immediately
	if err := db.Ping(); err != nil {
		fmt.Fprintln(os.Stderr, "error connecting to db:", err)
		os.Exit(1)
	}

	dbQueries := database.New(db)

	s := &state{
		db:  dbQueries,
		cfg: &cfg,
	}

	cmds := &commands{
		handlers: make(map[string]func(*state, command) error),
	}
	cmds.register("login", handlerLogin)
	cmds.register("register", handlerRegister)
	cmds.register("reset", handlerReset)
	cmds.register("users", handlerUsers)
	cmds.register("agg", handlerAgg)
	cmds.register("feeds", handlerFeeds)
	cmds.register("addfeed", middlewareLoggedIn(handlerAddFeed))
	cmds.register("follow", middlewareLoggedIn(handlerFollow))
	cmds.register("following", middlewareLoggedIn(handlerFollowing))
	cmds.register("unfollow", middlewareLoggedIn(handlerUnfollow))
	cmds.register("browse", middlewareLoggedIn(handlerBrowse))

	cmd := command{
		name: os.Args[1],
		args: os.Args[2:],
	}

	if err := cmds.run(s, cmd); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
