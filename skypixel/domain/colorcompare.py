"""Compare colors using the formulas from artificialair/seymoursniper."""

import math

Lab = tuple[float, float, float]


def rgb_to_hex(rgb: tuple[int, int, int]) -> str:
    return f"{rgb[0]:02X}{rgb[1]:02X}{rgb[2]:02X}"


def hex_to_lab(hex_code: str) -> Lab:
    red, green, blue = (int(hex_code[i : i + 2], 16) for i in (0, 2, 4))
    return rgb_to_lab((red, green, blue))


def rgb_to_lab(rgb: tuple[int, int, int]) -> Lab:
    return xyz_to_cielab(rgb_to_xyz(rgb))


def _linearize(channel: int) -> float:
    value = channel / 255
    if value > 0.04045:
        value = ((value + 0.055) / 1.055) ** 2.4
    else:
        value /= 12.92
    return value * 100


def rgb_to_xyz(rgb: tuple[int, int, int]) -> Lab:
    var_r, var_g, var_b = map(_linearize, rgb)
    x = var_r * 0.4124 + var_g * 0.3576 + var_b * 0.1805
    y = var_r * 0.2126 + var_g * 0.7152 + var_b * 0.0722
    z = var_r * 0.0193 + var_g * 0.1192 + var_b * 0.9505
    return x, y, z


def _lab_curve(value: float) -> float:
    if value > 0.008856:
        return value ** (1 / 3)
    return (7.787 * value) + (16 / 116)


def xyz_to_cielab(xyz: Lab) -> Lab:
    x_nat = _lab_curve(xyz[0] / 95.047)
    y_nat = _lab_curve(xyz[1] / 100)
    z_nat = _lab_curve(xyz[2] / 108.883)
    return (116 * y_nat) - 16, 500 * (x_nat - y_nat), 200 * (y_nat - z_nat)


def compare_delta_cie(lab1: Lab, lab2: Lab) -> float:
    """Return the CIE76 distance, which is the Euclidean distance in Lab space.

    This is not cached. A cache lookup costs more than the arithmetic, and
    colors.get_top_5 already caches the result of each search.
    """
    l1, a1, b1 = lab1
    l2, a2, b2 = lab2
    return math.sqrt((l1 - l2) ** 2 + (a1 - a2) ** 2 + (b1 - b2) ** 2)
