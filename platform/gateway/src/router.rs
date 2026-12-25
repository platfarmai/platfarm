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
/// 2. Match paths (prefix with boundary semantics, or start-anchored regex `m.start() == 0`).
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

            let score = Score {
                header_count: route.headers.len(),
                is_regex_with_positive_prio: is_regex && route.regex_priority > 0,
                regex_priority: if is_regex { route.regex_priority } else { 0 },
                matched_len,
                has_methods: !route.methods.is_empty(),
                is_regex,
                spec_len,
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
    header_count: usize,
    is_regex_with_positive_prio: bool,
    regex_priority: i32,
    matched_len: usize,
    has_methods: bool,
    is_regex: bool,
    spec_len: usize,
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
            if prefix == "/" {
                return Some((false, 1, 1));
            }
            let norm = prefix.trim_end_matches('/');
            if path == norm {
                return Some((false, norm.len(), prefix.len()));
            }
            if path.starts_with(norm) {
                let rest = &path[norm.len()..];
                if rest.starts_with('/') {
                    return Some((false, norm.len(), prefix.len()));
                }
            }
            None
        }
        PathMatcher::Regex { raw, regex } => {
            let m = regex.find(path)?;
            // Defense in depth: regexes are compiled start-anchored (`^(?:...)`), enforce m.start() == 0
            if m.start() != 0 {
                return None;
            }
            Some((true, m.end(), raw.len()))
        }
    }
}

/// Apply Kong `strip_path` + upstream `base_path` rewriting on the normalized path, preserving query string.
pub fn rewrite_upstream_uri(
    normalized_path: &str,
    raw_query: Option<&str>,
    matched_prefix_len: usize,
    strip_path: bool,
    upstream_base_path: &str,
) -> String {
    let stripped = if strip_path && matched_prefix_len > 0 && matched_prefix_len <= normalized_path.len() {
        let rest = &normalized_path[matched_prefix_len..];
        if rest.is_empty() {
            "/"
        } else if rest.starts_with('/') {
            rest
        } else {
            normalized_path
        }
    } else {
        normalized_path
    };

    let mut out = if upstream_base_path.is_empty() {
        stripped.to_string()
    } else if stripped == "/" {
        upstream_base_path.to_string()
    } else {
        format!("{}{}", upstream_base_path, stripped)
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
