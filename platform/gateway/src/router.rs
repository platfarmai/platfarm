use crate::config::{CompiledRoute, HeaderPattern, PathMatcher};
use std::collections::HashMap;
use std::sync::Arc;

#[derive(Debug, Clone)]
pub struct RouteMatch {
    pub route: Arc<CompiledRoute>,
    pub matched_prefix_len: usize,
}

/// Kong 3.x traditional/expressions route matching semantics on a normalized origin-form path:
/// 1. Filter by HTTP method (if route specifies methods) and header conditions (if route specifies headers).
/// 2. Match paths (prefix with strict segment boundary semantics, or start-anchored regex `m.start() == 0`).
/// 3. Rank candidates:
///    - More header conditions win (e.g. `accept: ~*text/html` browser_pages beats generic `/docs`)
///    - High-priority regex routes (e.g. `admin_routes` with `regex_priority: 100`) beat generic prefix routes
///    - Longer matched path wins (`/api/trade/public` beats `/api/trade` beats `/`)
///    - Method-constrained route beats wildcard route on same path (`open_api` POST beats `-protected`)
pub fn match_route(
    routes: &[Arc<CompiledRoute>],
    method: &str,
    normalized_path: &str,
    headers: &HashMap<String, String>,
) -> Option<RouteMatch> {
    let mut best: Option<(Score, RouteMatch)> = None;

    for (idx, route) in routes.iter().enumerate() {
        if !route.methods.is_empty() && !route.methods.iter().any(|m| m.eq_ignore_ascii_case(method))
        {
            continue;
        }
        if !match_headers(route, headers) {
            continue;
        }

        for pm in &route.paths {
            let Some((is_regex, matched_len, spec_len)) = match_path(pm, normalized_path) else {
                continue;
            };

            let match_weight = (!route.methods.is_empty() as u8)
                + (!route.headers.is_empty() as u8)
                + (!route.paths.is_empty() as u8);

            // Exact Kong 3.9 `traditional_compat` priority order (`kong/router/transform.lua:549-635`):
            // match_weight -> headers_count -> is_regex -> regex_priority -> prefix_len -> definition order
            let score = Score {
                match_weight,
                header_count: route.headers.len(),
                is_regex,
                regex_priority: if is_regex { route.regex_priority } else { 0 },
                uri_length: if is_regex { 0 } else { spec_len },
                neg_idx: -(idx as isize),
            };

            let replace = match &best {
                None => true,
                Some((best_score, _)) => score > *best_score,
            };

            if replace {
                best = Some((
                    score,
                    RouteMatch {
                        route: Arc::clone(route),
                        matched_prefix_len: matched_len,
                    },
                ));
            }
        }
    }

    best.map(|(_, m)| m)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
struct Score {
    match_weight: u8,
    header_count: usize,
    is_regex: bool,
    regex_priority: i32,
    uri_length: usize,
    neg_idx: isize,
}

fn match_headers(route: &CompiledRoute, headers: &HashMap<String, String>) -> bool {
    for hm in &route.headers {
        let Some(val) = headers.get(&hm.name) else {
            return false;
        };
        let ok = hm.patterns.iter().any(|pat| match pat {
            HeaderPattern::Exact(s) => val == s,
            HeaderPattern::Regex(re) => re.is_match(val),
        });
        if !ok {
            return false;
        }
    }
    true
}

fn match_path(pm: &PathMatcher, path: &str) -> Option<(bool, usize, usize)> {
    match pm {
        PathMatcher::Prefix(prefix) => {
            // Matches Kong 3.9 `traditional_compat` (`http.path ^= prefix`):
            // plain prefix routes match by exact byte prefix without an implicit `/` boundary.
            if path.starts_with(prefix.as_str()) {
                return Some((false, prefix.len(), prefix.len()));
            }
            None
        }
        PathMatcher::Regex { raw, regex } => {
            let m = regex.find(path)?;
            if m.start() != 0 {
                return None;
            }
            Some((true, m.end(), raw.len()))
        }
    }
}

/// Apply Kong `strip_path` + upstream `base_path` rewriting on the normalized path, preserving query string.
/// Handles both prefix and partial-regex `strip_path` cleanly (ensuring leading `/` when non-empty remainder lacks one).
pub fn rewrite_upstream_uri(
    normalized_path: &str,
    raw_query: Option<&str>,
    matched_prefix_len: usize,
    strip_path: bool,
    upstream_base_path: &str,
) -> String {
    let stripped: String =
        if strip_path && matched_prefix_len > 0 && matched_prefix_len <= normalized_path.len() {
            let rest = &normalized_path[matched_prefix_len..];
            if rest.is_empty() {
                "/".to_string()
            } else if rest.starts_with('/') {
                rest.to_string()
            } else {
                format!("/{rest}")
            }
        } else {
            normalized_path.to_string()
        };

    let mut out = if upstream_base_path.is_empty() {
        stripped
    } else if stripped == "/" {
        upstream_base_path.to_string()
    } else {
        format!("{upstream_base_path}{stripped}")
    };

    if out.is_empty() {
        out.push('/');
    }
    if let Some(q) = raw_query {
        if !q.is_empty() {
            out.push('?');
            out.push_str(q);
        }
    }
    out
}
