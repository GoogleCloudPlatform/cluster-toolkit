/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * Reads a cookie value by name from document.cookie.
 *
 * @param {string} name Cookie name to look up.
 * @return {?string} Decoded cookie value, or null if not present.
 */
function getCookie(name) {
  if (typeof name !== 'string' || !name || !document.cookie) {
    return null;
  }
  const encodedName = encodeURIComponent(name) + '=';
  const cookies = document.cookie.split(';');
  for (let i = 0; i < cookies.length; i++) {
    const cookie = cookies[i].trim();
    if (cookie.startsWith(encodedName)) {
      const rawValue = cookie.slice(encodedName.length);
      try {
        return decodeURIComponent(rawValue);
      } catch (e) {
        return rawValue;
      }
    }
  }
  return null;
}

const VALID_SAMESITE = Object.assign(Object.create(null), {
  strict: 'Strict',
  lax: 'Lax',
  none: 'None',
});

/**
 * Writes a cookie to document.cookie.
 *
 * @param {string} name Cookie name.
 * @param {*} value Cookie value (converted with String()).
 * @param {Object=} options Optional cookie attributes.
 * @param {(number|Date)=} options.expires Lifetime in days from now, or an
 *     expiration Date.
 * @param {string=} options.path Cookie path attribute.
 * @param {string=} options.sameSite SameSite attribute (defaults to 'Lax').
 * @param {boolean=} options.secure Secure attribute (defaults to true on HTTPS;
 *     forced true when sameSite is 'None').
 */
function setCookie(name, value, options) {
  if (typeof name !== 'string' || !name) {
    throw new TypeError('Cookie name must be a non-empty string.');
  }
  const opts = options || {};
  let cookie = encodeURIComponent(name) + '=' + encodeURIComponent(String(value));
  if (opts.expires instanceof Date && !Number.isNaN(opts.expires.getTime())) {
    cookie += '; expires=' + opts.expires.toUTCString();
  } else if (Number.isFinite(opts.expires)) {
    const date = new Date();
    date.setTime(date.getTime() + opts.expires * 864e5);
    cookie += '; expires=' + date.toUTCString();
  }
  if (opts.path !== undefined && opts.path !== null && opts.path !== '') {
    if (typeof opts.path !== 'string' || /[;\x00-\x1f\x7f]/.test(opts.path)) {
      throw new TypeError('Cookie path must be a string without semicolons or control characters.');
    }
    cookie += '; path=' + opts.path;
  }
  const rawSameSite = opts.sameSite !== undefined ? opts.sameSite : 'Lax';
  const sameSite = typeof rawSameSite === 'string' ?
      VALID_SAMESITE[rawSameSite.toLowerCase()] :
      undefined;
  if (!sameSite) {
    throw new TypeError('Cookie sameSite must be Strict, Lax, or None.');
  }
  cookie += '; SameSite=' + sameSite;
  const isHttps = typeof window !== 'undefined' &&
      window.location &&
      window.location.protocol === 'https:';
  const secure = opts.secure !== undefined ? opts.secure : isHttps;
  if (secure || sameSite === 'None') {
    cookie += '; Secure';
  }
  document.cookie = cookie;
}
