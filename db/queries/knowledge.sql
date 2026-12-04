-- name: CreateKBDocument :one
INSERT INTO kb_documents (organization_id, title, source, filename, content, created_by)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetKBDocument :one
SELECT * FROM kb_documents
WHERE id = $1 AND organization_id = $2;

-- name: ListKBDocuments :many
SELECT id, organization_id, title, source, filename, status, error, chunk_count,
       length(content) AS characters, created_at, updated_at
FROM kb_documents
WHERE organization_id = $1
ORDER BY created_at DESC;

-- name: CountKBDocuments :one
SELECT count(*) FILTER (WHERE status = 'ready') AS ready, count(*) AS total
FROM kb_documents
WHERE organization_id = $1;

-- name: DeleteKBDocument :execrows
DELETE FROM kb_documents
WHERE id = $1 AND organization_id = $2;

-- name: SetKBDocumentStatus :exec
UPDATE kb_documents SET status = $2, error = $3, chunk_count = $4
WHERE id = $1;

-- name: MarkAllKBDocumentsProcessing :many
UPDATE kb_documents SET status = 'processing', error = ''
WHERE organization_id = $1
RETURNING id;

-- name: DeleteKBChunks :exec
DELETE FROM kb_chunks
WHERE document_id = $1;

-- name: CreateKBChunk :exec
-- embedding is pgvector text, like "[0.1,0.2,...]".
INSERT INTO kb_chunks (organization_id, document_id, ordinal, content, embedding)
VALUES ($1, $2, $3, $4, sqlc.arg(embedding)::text::vector);

-- name: SearchKB :many
-- The chunks closest in meaning to the query, with their document titles.
SELECT c.id, c.document_id, c.content, d.title,
       (1 - (c.embedding <=> sqlc.arg(query)::text::vector))::float8 AS similarity
FROM kb_chunks c
JOIN kb_documents d ON d.id = c.document_id
WHERE c.organization_id = sqlc.arg(organization_id) AND d.status = 'ready'
ORDER BY c.embedding <=> sqlc.arg(query)::text::vector
LIMIT sqlc.arg(max_results);

-- name: UpdateAISettings :one
UPDATE organizations
SET ai_webchat = $2, ai_whatsapp = $3, ai_name = $4, ai_instructions = $5
WHERE id = $1
RETURNING *;

-- name: GetGeminiIntegration :one
SELECT * FROM integrations
WHERE organization_id = $1 AND kind = 'gemini'
ORDER BY created_at
LIMIT 1;
