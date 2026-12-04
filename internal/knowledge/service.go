package knowledge

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/gemini"
	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// ErrNoGemini means Gemini hasn't been connected yet.
var ErrNoGemini = errors.New("knowledge: connect Gemini under Settings → AI assistant first")

// Queue runs indexing in the background, as part of the caller's transaction.
type Queue interface {
	IndexDocument(ctx context.Context, tx pgx.Tx, orgID, docID uuid.UUID) error
}

// Service manages the knowledge base.
type Service struct {
	pool         *pgxpool.Pool
	integrations *integration.Service
	queue        Queue
	httpClient   *http.Client
	// RetryBackoff is the first delay before retrying a busy Gemini
	// (default 1 s, doubling). Tests make it short.
	RetryBackoff time.Duration
}

// NewService creates a Service. httpClient may be nil.
func NewService(pool *pgxpool.Pool, integ *integration.Service, httpClient *http.Client) *Service {
	return &Service{pool: pool, integrations: integ, httpClient: httpClient}
}

// SetQueue connects the background queue, created after the Service.
func (s *Service) SetQueue(q Queue) { s.queue = q }

// Client returns a Gemini client for the organization.
func (s *Service) Client(ctx context.Context, orgID uuid.UUID) (gemini.Client, error) {
	g, err := s.integrations.GeminiFor(ctx, orgID)
	if errors.Is(err, integration.ErrNotFound) {
		return gemini.Client{}, ErrNoGemini
	}
	if err != nil {
		return gemini.Client{}, err
	}
	if g.Status == store.IntegrationStatusDisabled {
		return gemini.Client{}, errors.New("knowledge: Gemini is turned off")
	}
	return gemini.Client{
		Base: g.Config.APIBase, Key: g.APIKey, ChatModel: g.Config.ChatModel, EmbedModel: g.Config.EmbedModel,
		HTTP: s.httpClient, Backoff: s.RetryBackoff,
	}, nil
}

// ---- adding and removing ----------------------------------------------------------

// Add stores a document and queues it for indexing.
func (s *Service) Add(ctx context.Context, actor store.User, title, content string, source store.KbSource, filename string) (store.KbDocument, error) {
	title = strings.TrimSpace(title)
	content = clean(content)
	switch {
	case title == "" || utf8.RuneCountInString(title) > 200:
		return store.KbDocument{}, &auth.FieldError{Field: "title", Message: "Give it a title of up to 200 characters."}
	case content == "":
		return store.KbDocument{}, &auth.FieldError{Field: "content", Message: "There's no text to add."}
	case utf8.RuneCountInString(content) > MaxCharacters:
		return store.KbDocument{}, &auth.FieldError{Field: "content", Message: fmt.Sprintf("That's too long. Split it into documents of up to %d characters.", MaxCharacters)}
	}
	var doc store.KbDocument
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		doc, err = q.CreateKBDocument(ctx, store.CreateKBDocumentParams{
			OrganizationID: actor.OrganizationID, Title: title, Source: source, Filename: filename,
			Content: content, CreatedBy: &actor.ID,
		})
		if err != nil {
			return err
		}
		if err := s.queue.IndexDocument(ctx, tx, actor.OrganizationID, doc.ID); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.KnowledgeAdded,
			TargetType: "knowledge", TargetID: doc.ID.String(), Meta: map[string]any{"name": title},
		})
	})
	return doc, err
}

// AddFAQ stores one question and its answer.
func (s *Service) AddFAQ(ctx context.Context, actor store.User, question, answer string) (store.KbDocument, error) {
	question, answer = strings.TrimSpace(question), strings.TrimSpace(answer)
	if question == "" {
		return store.KbDocument{}, &auth.FieldError{Field: "question", Message: "Write the question customers ask."}
	}
	if answer == "" {
		return store.KbDocument{}, &auth.FieldError{Field: "answer", Message: "Write the answer."}
	}
	doc, err := s.Add(ctx, actor, question, "Q: "+question+"\nA: "+answer, store.KbSourceFaq, "")
	var fe *auth.FieldError
	if errors.As(err, &fe) && fe.Field == "title" {
		fe.Field = "question"
	}
	return doc, err
}

// Upload adds a PDF, Word or text file.
func (s *Service) Upload(ctx context.Context, actor store.User, filename string, data []byte, title string) (store.KbDocument, error) {
	filename = path.Base(strings.ReplaceAll(filename, "\\", "/"))
	if len(data) > MaxUploadBytes {
		return store.KbDocument{}, &auth.FieldError{Field: "file", Message: "That file is larger than 10 MB."}
	}
	text, source, err := Extract(filename, data)
	if err != nil {
		msg := strings.TrimPrefix(err.Error(), "knowledge: ")
		return store.KbDocument{}, &auth.FieldError{Field: "file", Message: strings.ToUpper(msg[:1]) + msg[1:] + "."}
	}
	if strings.TrimSpace(title) == "" {
		title = strings.TrimSuffix(filename, path.Ext(filename))
	}
	return s.Add(ctx, actor, title, text, source, filename)
}

// Delete removes a document and its chunks.
func (s *Service) Delete(ctx context.Context, actor store.User, id uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		doc, err := q.GetKBDocument(ctx, store.GetKBDocumentParams{ID: id, OrganizationID: actor.OrganizationID})
		if err != nil {
			return err
		}
		if _, err := q.DeleteKBDocument(ctx, store.DeleteKBDocumentParams{ID: id, OrganizationID: actor.OrganizationID}); err != nil {
			return err
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: audit.KnowledgeDeleted,
			TargetType: "knowledge", TargetID: id.String(), Meta: map[string]any{"name": doc.Title},
		})
	})
}

// Reindex re-embeds every document, for example after changing the
// embedding model.
func (s *Service) Reindex(ctx context.Context, actor store.User) (int, error) {
	var n int
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		ids, err := store.New(tx).MarkAllKBDocumentsProcessing(ctx, actor.OrganizationID)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.queue.IndexDocument(ctx, tx, actor.OrganizationID, id); err != nil {
				return err
			}
		}
		n = len(ids)
		return nil
	})
	return n, err
}

//go:embed samples/*.md
var samples embed.FS

var sampleTitles = map[string]string{
	"faq.md":              "Frequently asked questions",
	"faq-bm.md":           "Soalan lazim",
	"shipping-returns.md": "Shipping, returns and warranty",
	"products.md":         "Products and prices",
}

// AddSamples adds the fictional Mino.AI knowledge base, for trying things out.
func (s *Service) AddSamples(ctx context.Context, actor store.User) (int, error) {
	entries, err := samples.ReadDir("samples")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		data, err := samples.ReadFile("samples/" + e.Name())
		if err != nil {
			return n, err
		}
		title := sampleTitles[e.Name()]
		if title == "" {
			title = e.Name()
		}
		if _, err := s.Add(ctx, actor, title+" (sample)", string(data), store.KbSourceText, e.Name()); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// ---- indexing and search ---------------------------------------------------------

// Index splits a document into chunks and stores their embeddings. It's run
// by the background queue; a temporary Gemini error (rate limit, busy) is
// returned so the queue tries again later, unless this is the last attempt.
func (s *Service) Index(ctx context.Context, orgID, docID uuid.UUID, finalAttempt bool) error {
	q := store.New(s.pool)
	doc, err := q.GetKBDocument(ctx, store.GetKBDocumentParams{ID: docID, OrganizationID: orgID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // deleted meanwhile
	}
	if err != nil {
		return err
	}
	fail := func(err error) error {
		var api *gemini.APIError
		if errors.As(err, &api) && api.Temporary() && !finalAttempt {
			return err
		}
		return q.SetKBDocumentStatus(ctx, store.SetKBDocumentStatusParams{ID: docID, Status: store.KbStatusFailed, Error: err.Error()})
	}
	client, err := s.Client(ctx, orgID)
	if err != nil {
		return fail(err)
	}
	chunks := Chunk(doc.Content)
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = "title: " + doc.Title + " | text: " + c
	}
	vectors, err := client.Embed(ctx, texts, gemini.TaskDocument)
	if err != nil {
		return fail(err)
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		if err := q.DeleteKBChunks(ctx, docID); err != nil {
			return err
		}
		for i, c := range chunks {
			if err := q.CreateKBChunk(ctx, store.CreateKBChunkParams{
				OrganizationID: orgID, DocumentID: docID, Ordinal: int32(i), Content: c,
				Embedding: gemini.VectorText(vectors[i]),
			}); err != nil {
				return err
			}
		}
		return q.SetKBDocumentStatus(ctx, store.SetKBDocumentStatusParams{ID: docID, Status: store.KbStatusReady, ChunkCount: int32(len(chunks))})
	})
}

// Hit is a chunk found by a search.
type Hit struct {
	DocumentID uuid.UUID
	Title      string
	Content    string
	Similarity float64
}

// Search finds the chunks closest in meaning to the query.
func (s *Service) Search(ctx context.Context, client gemini.Client, orgID uuid.UUID, query string, limit int) ([]Hit, error) {
	vecs, err := client.Embed(ctx, []string{query}, gemini.TaskQuery)
	if err != nil {
		return nil, err
	}
	rows, err := store.New(s.pool).SearchKB(ctx, store.SearchKBParams{
		OrganizationID: orgID, Query: gemini.VectorText(vecs[0]), MaxResults: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	hits := make([]Hit, len(rows))
	for i, r := range rows {
		hits[i] = Hit{DocumentID: r.DocumentID, Title: r.Title, Content: r.Content, Similarity: r.Similarity}
	}
	return hits, nil
}
