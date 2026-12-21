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

function getCookie(name) {
  if (!document.cookie) {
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

function setCookie(name, value, options) {
  const opts = options || {};
  let cookie = encodeURIComponent(name) + '=' + encodeURIComponent(String(value));
  if (typeof opts.expires === 'number') {
    const date = new Date();
    date.setTime(date.getTime() + opts.expires * 864e5);
    cookie += '; expires=' + date.toUTCString();
  }
  if (opts.path) {
    cookie += '; path=' + opts.path;
  }
  if (opts.sameSite) {
    cookie += '; SameSite=' + opts.sameSite;
  }
  document.cookie = cookie;
}
