# Changelog

## [4.5.3](https://github.com/rudderlabs/analytics-go/compare/v4.5.2...v4.5.3) (2026-12-24)


### Bug Fixes

* send userId-only events without a random anonymousId [SDK-7839] ([#120](https://github.com/rudderlabs/analytics-go/issues/120)) ([03a2b55](https://github.com/rudderlabs/analytics-go/commit/03a2b55042353034e2a79f94de891c56da0adf33))
* stop losing events on node count change and on close [SDK-7841] ([#122](https://github.com/rudderlabs/analytics-go/issues/122)) ([bcb3e6c](https://github.com/rudderlabs/analytics-go/commit/bcb3e6cd7fd52d48d41c89c3886448b5b25d9110))


### Miscellaneous

* enforce minimum sdk package test coverage ([#115](https://github.com/rudderlabs/analytics-go/issues/115)) ([2921fcf](https://github.com/rudderlabs/analytics-go/commit/2921fcf2b19067c723c2ca12289c18b5a27c8cc5))

## [4.5.2](https://github.com/rudderlabs/analytics-go/compare/v4.5.1...v4.5.2) (2026-12-02)


### Bug Fixes

* apply the default context to enqueued events ([#108](https://github.com/rudderlabs/analytics-go/issues/108)) ([3cb0d34](https://github.com/rudderlabs/analytics-go/commit/3cb0d3490910fbe1d537ab0e9eed121c169b2b0d))
* return error instead of panicking on nil messages in Enqueue ([#103](https://github.com/rudderlabs/analytics-go/issues/103)) ([d8ff442](https://github.com/rudderlabs/analytics-go/commit/d8ff4421ff725d3bb59deb074dd7f2ab314e913b))

## [4.5.1](https://github.com/rudderlabs/analytics-go/compare/v4.5.0...v4.5.1) (2026-11-05)


### Bug Fixes

* **before-enqueue:** treat panic(nil) during result validation as a hook error ([#99](https://github.com/rudderlabs/analytics-go/issues/99)) ([3d6951f](https://github.com/rudderlabs/analytics-go/commit/3d6951f840212a120cd7a51411d642760b8c337d))
* **before-enqueue:** validate send-fallback originals like no-hook calls ([#101](https://github.com/rudderlabs/analytics-go/issues/101)) ([89feb19](https://github.com/rudderlabs/analytics-go/commit/89feb19cb4921f08458a94269c38ea2d6882ee66))

## [4.5.0](https://github.com/rudderlabs/analytics-go/compare/v4.4.0...v4.5.0) (2026-11-04)


### Features

* add beforeEnqueue hook to drop or edit events before queueing ([#97](https://github.com/rudderlabs/analytics-go/issues/97)) ([505691a](https://github.com/rudderlabs/analytics-go/commit/505691a51ca0bbc255efc4588695171a2e3afba4))


### Bug Fixes

* use supported release app permissions ([#93](https://github.com/rudderlabs/analytics-go/issues/93)) ([7744726](https://github.com/rudderlabs/analytics-go/commit/7744726866f42c2cfccbd9c68add3bf5acd18010))

## [4.4.0](https://github.com/rudderlabs/analytics-go/compare/v4.3.1...v4.4.0) (2026-10-26)


### Features

* add Flush to send queued messages without closing the client ([#89](https://github.com/rudderlabs/analytics-go/issues/89)) ([33b5924](https://github.com/rudderlabs/analytics-go/commit/33b5924558a19d6329d51b60d341cdb556e085e3))


### Bug Fixes

* restore go sdk release notifications ([#81](https://github.com/rudderlabs/analytics-go/issues/81)) ([5f1b19e](https://github.com/rudderlabs/analytics-go/commit/5f1b19eeea6a131b279b8725174ff47b1da9a9cc))


### Miscellaneous

* apply security-first dependabot policy ([#90](https://github.com/rudderlabs/analytics-go/issues/90)) ([8de7d83](https://github.com/rudderlabs/analytics-go/commit/8de7d83ecdd5f92a429ccc0f0aaf8356dad37db7))
* bump the actions group across 1 directory with 2 updates ([#88](https://github.com/rudderlabs/analytics-go/issues/88)) ([64a9016](https://github.com/rudderlabs/analytics-go/commit/64a901667e1014d80c9a27b33eaca255de622c9a))

## [4.3.1](https://github.com/rudderlabs/analytics-go/compare/v4.3.0...v4.3.1) (2026-09-11)


### Miscellaneous

* bump the actions group across 1 directory with 7 updates ([#78](https://github.com/rudderlabs/analytics-go/issues/78)) ([da43c18](https://github.com/rudderlabs/analytics-go/commit/da43c18358d8f911ce00f9d1f5dfed328c2d543a))
* switch branding images to CDN URLs ([#80](https://github.com/rudderlabs/analytics-go/issues/80)) ([44cc8f0](https://github.com/rudderlabs/analytics-go/commit/44cc8f0ce88dd1641ce1cbcba1d2cef17d43ab32))
* update codeowners ([#77](https://github.com/rudderlabs/analytics-go/issues/77)) ([f942617](https://github.com/rudderlabs/analytics-go/commit/f942617099f65a1d39728ea3db4d93d8243544ec))

## [4.3.0](https://github.com/rudderlabs/analytics-go/compare/v4.2.3...v4.3.0) (2026-08-27)


### Features

* sdk-5290 improve go sdk context and version maintenance ([#73](https://github.com/rudderlabs/analytics-go/issues/73)) ([6775e7e](https://github.com/rudderlabs/analytics-go/commit/6775e7eb603a627165a50b0f0874719a88a792f5))


### Miscellaneous

* add DeepWiki badge to README.md ([#66](https://github.com/rudderlabs/analytics-go/issues/66)) ([758c2e7](https://github.com/rudderlabs/analytics-go/commit/758c2e73f6ebee878a267e0dcd9304a03131d708))
* add release-please configuration and housekeeping workflows ([#54](https://github.com/rudderlabs/analytics-go/issues/54)) ([dde8091](https://github.com/rudderlabs/analytics-go/commit/dde80918e713c68164c0dcecef7ede58249aa7dd))
* add release-please manifest and clean up workflow configuration ([#56](https://github.com/rudderlabs/analytics-go/issues/56)) ([00d8804](https://github.com/rudderlabs/analytics-go/commit/00d88048f818f39b26d0cca0b0db87d994864dff))
* apply security best practices from step security ([#58](https://github.com/rudderlabs/analytics-go/issues/58)) ([92d1c5c](https://github.com/rudderlabs/analytics-go/commit/92d1c5c88b0739d6cd0be1692a14e6c6a5ee2b21))
* bump actions/setup-go from 6.1.0 to 6.2.0 ([#55](https://github.com/rudderlabs/analytics-go/issues/55)) ([5bee2ae](https://github.com/rudderlabs/analytics-go/commit/5bee2aeec9b440968945e248e11f52755b507c7f))
* bump the actions group with 2 updates ([#63](https://github.com/rudderlabs/analytics-go/issues/63)) ([d68848c](https://github.com/rudderlabs/analytics-go/commit/d68848c5a5559c66076241ce516e16b78e6007a2))
* bump the actions group with 8 updates ([#72](https://github.com/rudderlabs/analytics-go/issues/72)) ([a802bbc](https://github.com/rudderlabs/analytics-go/commit/a802bbc31c5617c79a06f4e82bfb66ab007292e6))
* enable gosec security linter ([#62](https://github.com/rudderlabs/analytics-go/issues/62)) ([172de72](https://github.com/rudderlabs/analytics-go/commit/172de720dd16c92452ebd3db669d4d87e885a8ae))
* update readme with new branding images ([#74](https://github.com/rudderlabs/analytics-go/issues/74)) ([11eea78](https://github.com/rudderlabs/analytics-go/commit/11eea78a225772cb905294afb8914ab403b7e869))
* **vuln:** pin and bump action refs (SEC-171) ([#69](https://github.com/rudderlabs/analytics-go/issues/69)) ([34988eb](https://github.com/rudderlabs/analytics-go/commit/34988eb4790a89d4f2bea984c86d9a7a1831a20a))
* **vuln:** scope workflow permissions to least privilege (SEC-167) ([#71](https://github.com/rudderlabs/analytics-go/issues/71)) ([28a9ede](https://github.com/rudderlabs/analytics-go/commit/28a9ede40833ed928fadfcaae8899bf70f609265))
