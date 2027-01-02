# Changelog

## [1.4.0](https://github.com/gopcorn/dashboard/compare/v1.3.0...v1.4.0) (2027-01-02)


### Features

* **web:** use only the gopcorn colors, with the themes Butter and Dark roast ([#15](https://github.com/gopcorn/dashboard/issues/15)) ([b3cb272](https://github.com/gopcorn/dashboard/commit/b3cb2722286ee00262df4f817c1b7f1fcebf70ea))

## [1.3.0](https://github.com/gopcorn/dashboard/compare/v1.2.0...v1.3.0) (2027-01-01)


### Features

* log queries, a fields panel and the log lines of features processes on the Logs page ([#13](https://github.com/gopcorn/dashboard/issues/13)) ([73f2f90](https://github.com/gopcorn/dashboard/commit/73f2f90dcc2a4c4baf65f1a8846effa1a6ad7b22))
* **web:** restyle the dashboard with four gopcorn themes ([#11](https://github.com/gopcorn/dashboard/issues/11)) ([7e043b5](https://github.com/gopcorn/dashboard/commit/7e043b51305821b41cfde540a3d94f60eb4307d2))

## [1.2.0](https://github.com/gopcorn/dashboard/compare/v1.1.0...v1.2.0) (2026-12-22)


### Features

* **web:** add theme picker and motion ([70687f3](https://github.com/gopcorn/dashboard/commit/70687f35698d43b6e99512567be21da0329033f3))
* **web:** show kernel log lines on the Logs page ([43f5599](https://github.com/gopcorn/dashboard/commit/43f55999bccebd02f0ca8840c0d72fd97f229240))

## [1.1.0](https://github.com/gopcorn/dashboard/compare/v1.0.0...v1.1.0) (2026-12-22)


### Features

* redesign the dashboard around five pages ([cd8f106](https://github.com/gopcorn/dashboard/commit/cd8f10630680988d6cdb0c6aa23fe695352de1f0))
* redesign the dashboard around five pages ([3cc6468](https://github.com/gopcorn/dashboard/commit/3cc646836f08895bfa67149cb920f18255819119))

## 1.0.0 (2026-12-21)


### Features

* dashboard metrics, phase 6 (poller, metrics page, compare, CSV) ([78c373b](https://github.com/gopcorn/dashboard/commit/78c373bf35e813e0a692afd2e62b7767fd8f1d2c))
* first commit ([9565fe8](https://github.com/gopcorn/dashboard/commit/9565fe81168e52f0216cb5a791de90be5b460d64))
* poll kernel metrics every minute and store per-operation latency, errors and kernel samples ([59eaa3a](https://github.com/gopcorn/dashboard/commit/59eaa3aa131c6230f16aeb9033ba5678dbff90c0))
* **web:** accessibility pass, skip link, grouped palette results, contrast tokens, clean up ([5c5b9ce](https://github.com/gopcorn/dashboard/commit/5c5b9cefa2edf421f5f3665e28a698eebceb0261))
* **web:** command palette, search page, toasts and small-screen fixes ([4516010](https://github.com/gopcorn/dashboard/commit/451601046e8fdee0247cf97624dcc132ba2fe418))
* **web:** compare with yesterday and between kernels, fleet metrics strip, CSV export ([27677b0](https://github.com/gopcorn/dashboard/commit/27677b049b2cea84a3827e5dbcf7371034248e44))
* **web:** features page with side panel, rollout, tenant switches and per-kernel results ([4293408](https://github.com/gopcorn/dashboard/commit/4293408f04bb9bf9ace67de2a9ec0953fd399821))
* **web:** history page with ranges, axes and marks for admin changes ([87054fb](https://github.com/gopcorn/dashboard/commit/87054fb63a4e07fea0dca165e8f1d419e3b9ce3e))
* **web:** metrics page with latency and error charts, operations table and top error codes ([7c3d7c7](https://github.com/gopcorn/dashboard/commit/7c3d7c7195c821819128abcd8a51aa24aa94adb5))
* **web:** new fleet page with health banner, tiles, attention list and recent changes ([ac2c731](https://github.com/gopcorn/dashboard/commit/ac2c731edc94a14362ebbd58726b5cad114222ab))
* **web:** new kernel page with header, tiles, history card and cards for tables ([acb5222](https://github.com/gopcorn/dashboard/commit/acb5222c06a637aaa9afed2cf725f5142b74df0b))
* **web:** new look: Atkinson fonts, three stylesheets, left rail and top bar ([8eacf36](https://github.com/gopcorn/dashboard/commit/8eacf3653b15e3971898e938a472b629728a3b56))
* **web:** operations list and operation page with kernel comparison ([d744b2e](https://github.com/gopcorn/dashboard/commit/d744b2e4714cec5106cf1346476f523ad2b58e4a))
* **web:** restyle sign-in, account, users and every other page ([275014c](https://github.com/gopcorn/dashboard/commit/275014c194754dc80af4a2fbc40117ca275cdb38))
* **web:** structured data pages, alerts with silence reasons, filters for failures and audit ([cacf017](https://github.com/gopcorn/dashboard/commit/cacf01755ef49ef853f50116d896d51db88745fe))
* **web:** theme and density switches, live counts in the rail ([c6936c1](https://github.com/gopcorn/dashboard/commit/c6936c1b6ee29aa5c51110e7b0c55ac3eb802b17))


### Bug Fixes

* make the metrics pages follow the accessibility rules ([b416877](https://github.com/gopcorn/dashboard/commit/b416877abf00a82f699dd9c4607884cf2d3358c5))
* the kernel needs v1.7.0 or later, not v2.0.0 ([1524289](https://github.com/gopcorn/dashboard/commit/15242895f3619dc8d6286194f3e7df640e0dda36))
* **web:** Referrer-Policy same-origin, so a form post keeps its Origin ([427997f](https://github.com/gopcorn/dashboard/commit/427997f701f3c1f56d9578789a43ae46eb65822d))
* **web:** the cross-site refusal says which address the dashboard expects ([ed4fab4](https://github.com/gopcorn/dashboard/commit/ed4fab4b36a22e81a0264e02291314dd6aaef478))
