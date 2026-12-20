---
name: emil-motion-craft
description: >-
  Инженерия тактильных микро-интеракций, оптических радиусов и плавных кривых торможения (Emil Kowalski, Rauno Freiberg, Vercel Web Interface Guidelines) для полировки продуктовых интерфейсов.
required_env: []
---

# Design Engineering & Tactile Motion Craft

Apply these non-negotiable laws to separate studio-grade interfaces from generic AI output:

## 1. Optical & Structural Laws (Anti-Slop)
1. **Concentric Border Radii**: Whenever a rounded element sits inside a padded container, enforce `outer_radius = inner_radius + padding` (e.g., `inner 8px + padding 8px = outer 16px`). Mismatched radii look cheap immediately.
2. **Luminance Over Borders**: Avoid "box-inside-box-inside-box" clutter. Group related information with whitespace (`24px-32px`) and subtle surface luminance steps; reserve `1px` hairlines (`rgba(255,255,255,0.07)` dark / `rgba(0,0,0,0.07)` light) only for primary structural boundaries.
3. **Tabular Numerals**: Always set `font-variant-numeric: tabular-nums;` on live timers, turn counters, token counts, and quota percentages so numbers never jitter horizontally as they update.
4. **Long Prompt / Goal Clamping**: Never allow a long multi-paragraph user goal or title to push workspace content off screen. Clamp header goals to **2 lines** in a dedicated `Task Brief` container with a clean inline disclosure toggle.
5. **Custom Select Precision**: Style all `<select>` elements with `appearance: none; -webkit-appearance: none;`, matching control height (`30px`–`36px`), `padding-right: 30px`, and a clean `1.5px` encoded SVG chevron at `right 10px center`.

## 2. Emil Kowalski's Laws of UI Motion
1. **Speed & Interruptibility**: Product UI transitions must be fast (`140ms–220ms` for micro-states, `220ms–260ms` for drawers/modals) using CSS `transition` so rapid user clicks interrupt and reverse smoothly mid-flight.
2. **Deceleration Curves Only (`ease-out`)**: Ban default `ease-in-out` and bouncy overshoot springs on serious tools. Use crisp deceleration: `--ease: cubic-bezier(0.16, 1, 0.3, 1)` for entering drawers, split panes, and popovers.
3. **Never Animate from `scale(0)`**: Popovers, command palettes, and modals must enter from `opacity: 0; transform: translateY(4px) scale(0.97)` -> `opacity: 1; transform: translateY(0) scale(1)`.
4. **Motion Must Earn Its Existence**: Every animation must either (a) confirm an action, (b) maintain spatial continuity, or (c) direct eye focus to live agent activity (e.g., subtle directional pulse along an active `@from -> @to` graph edge). Delete purely decorative motion.
5. **Respect `prefers-reduced-motion`**: Wrap non-essential motion in `@media (prefers-reduced-motion: no-preference)`.
