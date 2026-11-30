mod cli;
mod modes;

use zdx_engine::assets::BundledAssets;
use zdx_engine::core::interrupt;

/// The embedded asset content. Registered here, at the binary boundary, so
/// `zdx-engine` and `zdx-providers` do not depend on `zdx-assets`.
static BUNDLED_ASSETS: BundledAssets = zdx_engine::bundled_assets!(zdx_assets);

fn main() {
    zdx_engine::assets::register(&BUNDLED_ASSETS);
    if let Err(e) = cli::run() {
        if e.downcast_ref::<interrupt::InterruptedError>().is_some() {
            std::process::exit(130);
        }
        eprintln!("{e:#}"); // pretty anyhow chain
        std::process::exit(1);
    }
}
