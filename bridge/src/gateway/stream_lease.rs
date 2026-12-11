use std::{
    collections::HashMap,
    sync::{Arc, Mutex},
    time::Duration,
};

use axum::{
    Router,
    body::Body,
    extract::{Request, State},
    http::{HeaderValue, Method, Uri},
    middleware::{self, Next},
    response::Response,
};
use futures::{StreamExt, stream};
use tower::ServiceExt;

pub(crate) const STREAM_LEASE_HEADER: &str = "deerflow-stream-lease";
const CONNECTION: &str = "acp-connection-id";
const SESSION: &str = "acp-session-id";

#[derive(Clone)]
struct Leases {
    sdk: Router,
    generations: Arc<Mutex<HashMap<HeaderValue, Arc<()>>>>,
}

pub(super) fn track(sdk: Router) -> Router {
    let leases = Leases {
        sdk: sdk.clone(),
        generations: Default::default(),
    };
    sdk.layer(middleware::from_fn_with_state(leases, track_stream))
}

// A v2 Bridge keeps one connection-wide SSE stream open for its lifetime.
// Session-specific streams and other clients have independent lifetimes.
async fn track_stream(State(leases): State<Leases>, req: Request, next: Next) -> Response {
    if !req
        .headers()
        .get(STREAM_LEASE_HEADER)
        .is_some_and(|v| v == "connection")
        || req.headers().contains_key(SESSION)
    {
        return next.run(req).await;
    }
    let initialize = req.method() == Method::POST && !req.headers().contains_key(CONNECTION);
    let get = req.method() == Method::GET;
    let path = req.uri().clone();
    let response = next.run(req).await;
    if !response.status().is_success() || !(initialize || get) {
        return response;
    }
    let Some(id) = response.headers().get(CONNECTION).cloned() else {
        return response;
    };
    let generation = Arc::new(());
    leases
        .generations
        .lock()
        .unwrap()
        .insert(id.clone(), generation.clone());
    let lease = StreamLease {
        leases,
        id,
        generation,
        path,
        grace: if initialize {
            Duration::from_secs(30)
        } else {
            Duration::from_secs(2)
        },
    };
    if initialize {
        // Also collect a client that died before opening its first stream.
        drop(lease);
        return response;
    }
    let (parts, body) = response.into_parts();
    let data = stream::unfold(
        (body.into_data_stream(), lease),
        |(mut body, lease)| async { Some((body.next().await?, (body, lease))) },
    );
    Response::from_parts(parts, Body::from_stream(data))
}

struct StreamLease {
    leases: Leases,
    id: HeaderValue,
    generation: Arc<()>,
    path: Uri,
    grace: Duration,
}

impl Drop for StreamLease {
    fn drop(&mut self) {
        let leases = self.leases.clone();
        let id = self.id.clone();
        let generation = self.generation.clone();
        let path = self.path.clone();
        let grace = self.grace;
        tokio::spawn(async move {
            tokio::time::sleep(grace).await;
            {
                let mut all = leases.generations.lock().unwrap();
                if !all
                    .get(&id)
                    .is_some_and(|current| Arc::ptr_eq(current, &generation))
                {
                    return; // a replacement stream now owns this connection
                }
                all.remove(&id);
            }
            // Use the SDK's normal teardown on exactly the authenticated
            // connection whose response body closed. An earlier DELETE is harmless.
            let close = Request::delete(path)
                .header(CONNECTION, id)
                .body(Body::empty())
                .unwrap();
            let _ = leases.sdk.oneshot(close).await;
        });
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::{http::StatusCode, response::IntoResponse, routing::get};
    use tokio::sync::mpsc;

    #[tokio::test]
    async fn only_the_last_connection_stream_releases_its_own_transport() {
        let (closed, mut observed) = mpsc::unbounded_channel();
        let sdk = Router::new().route(
            "/acp",
            get(|req: Request| async move {
                (
                    [(CONNECTION, req.headers()[CONNECTION].clone())],
                    Body::empty(),
                )
                    .into_response()
            })
            .delete(move |req: Request| async move {
                closed.send(req.headers()[CONNECTION].clone()).unwrap();
                StatusCode::ACCEPTED
            }),
        );
        let gateway = track(sdk);
        let open = |id: &'static str, session: bool| {
            let mut req = Request::get("/acp")
                .header(STREAM_LEASE_HEADER, "connection")
                .header(CONNECTION, id);
            if session {
                req = req.header(SESSION, "conversation");
            }
            gateway.clone().oneshot(req.body(Body::empty()).unwrap())
        };
        let original = open("one", false).await.unwrap();
        let replacement = open("one", false).await.unwrap();
        drop(original);
        drop(open("one", true).await.unwrap());
        drop(open("two", false).await.unwrap());
        let timeout = Duration::from_secs(6);
        assert_eq!(
            tokio::time::timeout(timeout, observed.recv())
                .await
                .unwrap()
                .unwrap(),
            "two"
        );
        drop(replacement);
        assert_eq!(
            tokio::time::timeout(timeout, observed.recv())
                .await
                .unwrap()
                .unwrap(),
            "one"
        );
        assert!(observed.try_recv().is_err());
    }
}
