package historysearch

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/embedding"
	"github.com/taigrr/crush/internal/message"
	"github.com/taigrr/crush/internal/session"
)

// TestSearch_IncludesArchivedSessions verifies that a query matching a
// message in an archived session still surfaces the hit AND labels it with
// the archived session's title (rather than "(untitled)").
func TestSearch_IncludesArchivedSessions(t *testing.T) {
	t.Cleanup(db.ResetPool)
	ctx := t.Context()

	dataDir := db.TempDataDir(t)
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)

	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q)

	sess, err := sessions.Create(ctx, "Archived Project Notes")
	require.NoError(t, err)
	_, err = messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "notes about the monorepo layout"}},
	})
	require.NoError(t, err)
	require.NoError(t, sessions.Archive(ctx, sess.ID))

	emb := embedding.Build(q, embedding.Params{})
	res, err := Search(ctx, messages, sessions, emb, "monorepo", Options{Scope: ScopeAll, Limit: 10})
	require.NoError(t, err)

	require.Equal(t, 1, res.Total, "archived session message must be searchable")
	require.Equal(t, "Archived Project Notes", res.Hits[0].SessionTitle,
		"archived session hit must carry its title")
}

func TestSearch_ExcludeArchived(t *testing.T) {
	t.Cleanup(db.ResetPool)
	ctx := t.Context()

	conn, err := db.Connect(ctx, db.TempDataDir(t))
	require.NoError(t, err)
	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q)

	live, err := sessions.Create(ctx, "Live")
	require.NoError(t, err)
	old, err := sessions.Create(ctx, "Old")
	require.NoError(t, err)
	for _, id := range []string{live.ID, old.ID} {
		_, err = messages.Create(ctx, id, message.CreateMessageParams{
			Role:  message.User,
			Parts: []message.ContentPart{message.TextContent{Text: "monorepo layout"}},
		})
		require.NoError(t, err)
	}
	require.NoError(t, sessions.Archive(ctx, old.ID))
	emb := embedding.Build(q, embedding.Params{})

	res, err := Search(ctx, messages, sessions, emb, "monorepo", Options{Limit: 10, ExcludeArchived: true})
	require.NoError(t, err)
	require.Equal(t, 1, res.Total)
	require.Equal(t, live.ID, res.Hits[0].SessionID)

	res, err = Search(ctx, messages, sessions, emb, "monorepo", Options{Limit: 10, ExcludeArchived: true, SessionID: old.ID})
	require.NoError(t, err)
	require.Equal(t, 1, res.Total, "an explicit session is searched even when archived")

	cross, err := SearchAcrossOpts(ctx, []Source{{Root: "/r", Messages: messages, Sessions: sessions, Emb: emb}}, "monorepo", CrossOptions{SessionLimit: 10, ExcludeArchived: true})
	require.NoError(t, err)
	require.Equal(t, 1, cross.Total)
	require.Equal(t, live.ID, cross.Hits[0].SessionID)
}
