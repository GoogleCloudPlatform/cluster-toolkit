# django-dynamic-formset (`jquery.formset.js`)

- **Upstream:** https://github.com/elo80ka/django-dynamic-formset
- **Version:** `1.5-pre`
- **License:** BSD-3-Clause (`LICENSE`; see also the file header in `jquery.formset.js` stating "New BSD License" — note that upstream's `package.json` separately lists `BSD-2-Clause`)
- **Local modifications:**
  - Commit `4c7f03dd1` (#6811) switched action link and hidden input creation to DOM APIs (`createActionLink`, `document.createElement`) instead of HTML string concatenation and `javascript:` URLs.
  - Fixed a missing closing `]` in the `addContainerClass` attribute selector, escaped dynamic `prefix` and attribute selector values, replaced deprecated `$.trim()` with `String.prototype.trim()`, and resolved string `formTemplate` selectors via `$(document).find()`.
  - Because these fixes are not present in upstream `elo80ka/django-dynamic-formset`, this file remains checked in under `third_party/` rather than being loaded from a CDN.
