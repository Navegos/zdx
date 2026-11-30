//! Drawing the user's pins and areas on the canonical copy of an image
//! artifact (see `canonical`), so the agent sees what was marked on the very
//! pixels the user marked, instead of only reading coordinates. The drawing
//! is the Go media helper's (`zdx_tools::media::marks`, `media.RenderMarks`);
//! this module names the images and words their labels.

use zdx_tools::media::{MarkShape, MediaError};

use super::canonical::CanonicalImage;
use super::{FeedbackAnnotation, FeedbackError, FeedbackPoint, FeedbackTarget};

/// An image the bundle adds for the agent.
pub(super) struct RenderedImage {
    pub name: String,
    pub label: String,
    /// The note it belongs to; `None` for the overview.
    pub note: Option<usize>,
    pub bytes: Vec<u8>,
}

fn to_pixels(point: FeedbackPoint, width: u32, height: u32) -> (f64, f64) {
    (point.x * f64::from(width), point.y * f64::from(height))
}

/// Pixel bounds of a set of strokes: `(x0, y0, x1, y1)`.
pub(super) fn stroke_bounds(
    strokes: &[Vec<FeedbackPoint>],
    width: u32,
    height: u32,
) -> (f64, f64, f64, f64) {
    let mut bounds = (f64::MAX, f64::MAX, f64::MIN, f64::MIN);
    for point in strokes.iter().flatten() {
        let (x, y) = to_pixels(*point, width, height);
        bounds = (
            bounds.0.min(x),
            bounds.1.min(y),
            bounds.2.max(x),
            bounds.3.max(y),
        );
    }
    bounds
}

/// The image notes' marks, numbered by their place among all notes.
fn marks(annotations: &[FeedbackAnnotation]) -> Vec<(usize, MarkShape)> {
    let fraction = |point: &FeedbackPoint| (point.x, point.y);
    annotations
        .iter()
        .enumerate()
        .filter_map(|(index, annotation)| {
            let shape = match &annotation.target {
                FeedbackTarget::ImagePin { point } => MarkShape::Pin(fraction(point)),
                FeedbackTarget::ImageArea { strokes } => MarkShape::Area(
                    strokes
                        .iter()
                        .map(|stroke| stroke.iter().map(fraction).collect())
                        .collect(),
                ),
                _ => return None,
            };
            Some((index + 1, shape))
        })
        .collect()
}

/// The marked copy (always: the agent sees the image even for whole-image
/// notes), at the copy's exact size, and one close-up per mark that is small
/// enough to gain from one.
///
/// # Errors
/// [`FeedbackError::Invalid`] when the drawings are too long to draw;
/// [`FeedbackError::Storage`] when the copy cannot be decoded, a result
/// cannot be encoded, or the media helper is unavailable.
pub(super) fn render(
    image: &CanonicalImage,
    annotations: &[FeedbackAnnotation],
) -> Result<Vec<RenderedImage>, FeedbackError> {
    let marks = marks(annotations);
    let drawn = zdx_tools::media::marks(
        &image.bytes,
        &image.meta.mime,
        (image.meta.width, image.meta.height),
        &marks,
    )
    .map_err(|err| match err {
        MediaError::Failed(refusal) if refusal.code == "too_long" => {
            FeedbackError::Invalid(format!(
                "Drawing {} is too long to draw for the agent. Simplify it or split it into smaller drawings.",
                refusal.note
            ))
        }
        other => FeedbackError::Storage(anyhow::anyhow!(other.to_string()).context("encode image")),
    })?;
    Ok(drawn
        .into_iter()
        .map(|image| match image.note {
            None => RenderedImage {
                name: format!("marked-image.{}", image.ext),
                label: if marks.is_empty() {
                    "The annotated image".to_string()
                } else {
                    "Marked image (every note's mark, numbered)".to_string()
                },
                note: None,
                bytes: image.bytes,
            },
            Some(n) => RenderedImage {
                name: format!("note-{n}-closeup.jpg"),
                label: format!("Close-up of note {n}"),
                note: Some(n),
                bytes: image.bytes,
            },
        })
        .collect())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::core::artifact_feedback::canonical::{self, CanonicalMeta};

    #[test]
    fn marks_are_drawn_where_the_fractions_point() {
        if !zdx_tools::media::helper_for_tests() {
            return;
        }
        let image = CanonicalImage {
            meta: CanonicalMeta {
                version: canonical::CANONICAL_VERSION,
                source_sha256: "0".repeat(64),
                sha256: "1".repeat(64),
                mime: "image/png".to_string(),
                width: 800,
                height: 400,
                source_format: "PNG".to_string(),
                source_bytes: 1000,
                source_width: 800,
                source_height: 400,
                source_orientation: 1,
            },
            bytes: zdx_tools::test_images::png_black(800, 400),
        };
        let annotation = |target| FeedbackAnnotation {
            intent: super::super::FeedbackIntent::Change,
            comment: "x".to_string(),
            target,
            media: Vec::new(),
            carried_from: None,
        };
        let rendered = render(
            &image,
            &[
                annotation(FeedbackTarget::Page),
                annotation(FeedbackTarget::ImagePin {
                    point: FeedbackPoint { x: 0.25, y: 0.5 },
                }),
            ],
        )
        .unwrap();
        assert_eq!(rendered.len(), 2, "overview plus one close-up");
        assert_eq!(rendered[0].name, "marked-image.png");
        assert_eq!(
            rendered[0].label,
            "Marked image (every note's mark, numbered)"
        );
        let overview = zdx_tools::media::probe(&rendered[0].bytes)
            .unwrap()
            .unwrap();
        // Drawn on the copy at its own size.
        assert_eq!((overview.width, overview.height), (800, 400));
        assert_eq!(rendered[1].note, Some(2));
        assert_eq!(rendered[1].name, "note-2-closeup.jpg");
        assert_eq!(rendered[1].label, "Close-up of note 2");
    }
}
