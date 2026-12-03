//! The OpenAPI description, served unauthenticated like the Node route: it
//! contains no secrets, and an agent should be able to read it before
//! minting a token.

use axum::http::{HeaderValue, header};
use axum::response::{IntoResponse, Response};

/// The document lives in openapi.json so it can be linted and diffed.
const DOCUMENT: &str = include_str!("openapi.json");
/// The document only changes with a release: cacheable for an hour.
const CACHE_CONTROL: &str = "public, max-age=3600";

/// GET /api/v1/openapi.json
pub async fn document() -> Response {
    (
        [
            (
                header::CONTENT_TYPE,
                HeaderValue::from_static("application/json"),
            ),
            (
                header::CACHE_CONTROL,
                HeaderValue::from_static(CACHE_CONTROL),
            ),
        ],
        DOCUMENT,
    )
        .into_response()
}
