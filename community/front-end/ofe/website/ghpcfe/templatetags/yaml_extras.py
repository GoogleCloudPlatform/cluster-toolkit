# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import yaml
from django import template
from django.utils.safestring import mark_safe

from ..cluster_manager import utils

register = template.Library()


@register.filter
def yaml_str(value):
    """Render value as a one-line quoted YAML string, or null if it is blank."""
    text = utils.escape_bp_expr(value)
    if not text:
        return "null"
    return mark_safe(
        yaml.safe_dump(text, default_style='"', width=float("inf")).rstrip()
    )
